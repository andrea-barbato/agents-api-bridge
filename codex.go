package main

// Codex behind the same API (config "agent": "codex"). No hooks and no tmux: the server runs
// `codex app-server` (JSON-RPC over stdio, one JSON object per line) in the agent's folder and drives it.
// The session id is the Codex thread id. Each message is one turn (text plus its images as localImage
// inputs); the turn's last agent message is the reply, thread/tokenUsage/updated its tokens. /clear
// starts a new thread; /model and /effort apply from the next turn (turn/start takes both).

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const codexTurnMax = 10 * time.Minute

// rpcClient is a JSON-RPC 2.0 peer on a child process's stdio.
type rpcClient struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	mu      sync.Mutex // writes
	nextID  atomic.Int64
	pending sync.Map // id → chan rpcMessage
	notes   chan rpcMessage
	done    chan struct{}
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

var codexCommand = func(cwd string) *exec.Cmd {
	cmd := exec.Command(which("codex", homeDir()+"/.local/bin/codex", "/usr/local/bin/codex", "/opt/homebrew/bin/codex"), "app-server")
	cmd.Dir = cwd
	return cmd
}

func startRPC(cmd *exec.Cmd) (*rpcClient, error) {
	if cmd.Path == "" {
		return nil, errors.New("codex not found")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &rpcClient{cmd: cmd, stdin: stdin, notes: make(chan rpcMessage, 256), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1<<20), 64<<20)
		for scanner.Scan() {
			var m rpcMessage
			if json.Unmarshal(scanner.Bytes(), &m) != nil {
				continue
			}
			switch {
			case m.Method != "" && len(m.ID) > 0: // a request from the server: we approve nothing
				c.reply(m.ID, nil, &rpcError{-32601, "not supported by claude-app-bridge"})
			case m.Method != "":
				select {
				case c.notes <- m:
				default: // nobody is reading (between turns): drop
				}
			case len(m.ID) > 0:
				if ch, ok := c.pending.LoadAndDelete(string(m.ID)); ok {
					ch.(chan rpcMessage) <- m
				}
			}
		}
	}()
	return c, nil
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *rpcClient) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.stdin.Write(append(data, '\n'))
	return err
}

func (c *rpcClient) reply(id json.RawMessage, result any, rpcErr *rpcError) {
	message := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		message["error"] = rpcErr
	} else {
		message["result"] = result
	}
	c.write(message)
}

func (c *rpcClient) notify(method string, params any) error {
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		message["params"] = params
	}
	return c.write(message)
}

func (c *rpcClient) call(method string, params any, timeout time.Duration, into any) error {
	id := c.nextID.Add(1)
	key := fmt.Sprint(id)
	ch := make(chan rpcMessage, 1)
	c.pending.Store(key, ch)
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.pending.Delete(key)
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		if into != nil {
			return json.Unmarshal(m.Result, into)
		}
		return nil
	case <-c.done:
		return fmt.Errorf("%s: codex app-server exited", method)
	case <-time.After(timeout):
		c.pending.Delete(key)
		return fmt.Errorf("%s: no answer in %s", method, timeout)
	}
}

func (c *rpcClient) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *rpcClient) close() {
	c.stdin.Close()
	if c.cmd.Process != nil {
		c.cmd.Process.Kill()
	}
	c.cmd.Wait()
}

// codexDriver serves the queue with Codex. Requests from the HTTP side (clear, model) go through ops so
// that only the driver's goroutine touches the app-server.
type codexDriver struct {
	config Config
	db     *store
	ops    chan func(*codexDriver)
	rpc    *rpcClient
	thread string
	busy   atomic.Bool
	ready  atomic.Bool
}

func newCodexDriver(config Config, db *store) *codexDriver {
	return &codexDriver{config: config, db: db, ops: make(chan func(*codexDriver), 4)}
}

// do runs op on the driver's goroutine and waits for it.
func (d *codexDriver) do(op func(*codexDriver)) {
	done := make(chan struct{})
	d.ops <- func(d *codexDriver) { op(d); close(done) }
	<-done
}

// connect starts the app-server and opens (resumes or starts) the API thread.
func (d *codexDriver) connect() error {
	if d.rpc != nil && d.rpc.alive() && d.thread != "" {
		return nil
	}
	if d.rpc != nil {
		d.rpc.close()
	}
	d.rpc, d.thread = nil, ""
	rpc, err := startRPC(codexCommand(d.config.Cwd))
	if err != nil {
		return err
	}
	if err := rpc.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "claude-app-bridge", "version": version},
		"capabilities": nil}, 30*time.Second, nil); err != nil {
		rpc.close()
		return err
	}
	rpc.notify("initialized", nil)
	d.rpc = rpc
	session := apiSession(d.config, d.db)
	var opened struct{ Thread struct{ ID string } }
	if session != "" && rpc.call("thread/resume", map[string]any{"threadId": session}, 60*time.Second, &opened) == nil && opened.Thread.ID != "" {
		d.thread = opened.Thread.ID
		return nil
	}
	return d.newThread()
}

// newThread starts an empty thread and makes it the API session; queued messages follow it.
func (d *codexDriver) newThread() error {
	var opened struct{ Thread struct{ ID string } }
	params := map[string]any{"cwd": d.config.Cwd, "approvalPolicy": "never", "sandbox": "read-only"}
	if model := orDefault(getMeta(d.db, "model"), d.config.Model); model != "" {
		params["model"] = model
	}
	if err := d.rpc.call("thread/start", params, 60*time.Second, &opened); err != nil {
		return err
	}
	old := apiSession(d.config, d.db)
	d.thread = opened.Thread.ID
	return d.db.tx(func(q Q) error {
		if err := putMeta(q, "session_live", d.thread); err != nil {
			return err
		}
		_, err := q.Exec("UPDATE messages SET session=? WHERE session=? AND status='ready'", d.thread, old)
		return err
	})
}

// run serves the queue until stop closes.
func (d *codexDriver) run(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			if d.rpc != nil {
				d.rpc.close()
			}
			return
		case op := <-d.ops:
			op(d)
			continue
		case <-time.After(hookPoll):
		}
		if err := d.connect(); err != nil {
			d.ready.Store(false)
			hookLog(d.config.dir, "codex: "+err.Error())
			sleepFn(5 * time.Second)
			continue
		}
		d.ready.Store(true)
		if !d.db.hasReady(d.thread) {
			continue
		}
		messages, err := d.db.claim(d.thread)
		if err != nil {
			continue
		}
		for _, m := range messages {
			d.busy.Store(true)
			d.turn(m)
			d.busy.Store(false)
		}
	}
}

// codexInput: the message's text and its images as local files (Codex attaches them to the turn).
func codexInput(m message) []any {
	input := []any{map[string]any{"type": "text", "text": m.Text, "text_elements": []any{}}}
	for _, path := range strings.Split(m.MediaPath, "\n") {
		if ext := strings.ToLower(filepath.Ext(path)); ext == ".jpg" || ext == ".png" || ext == ".webp" {
			input = append(input, map[string]any{"type": "localImage", "path": path})
		}
	}
	return input
}

// turn runs one message as one turn and stores the reply (or the error as no reply).
func (d *codexDriver) turn(m message) {
	params := map[string]any{"threadId": d.thread, "input": codexInput(m)}
	model := orDefault(getMeta(d.db, "model"), d.config.Model)
	if model != "" {
		params["model"] = model
	}
	if effort := getMeta(d.db, "effort"); effort != "" {
		params["effort"] = effort
	}
	for len(d.rpc.notes) > 0 { // leftovers of an earlier turn
		<-d.rpc.notes
	}
	var started struct{ Turn struct{ ID string } }
	reply, usage, failure := "", "", ""
	if err := d.rpc.call("turn/start", params, 60*time.Second, &started); err != nil {
		failure = err.Error()
	} else {
		reply, usage, failure = d.collect(started.Turn.ID)
	}
	if failure != "" {
		hookLog(d.config.dir, "codex turn: "+failure)
	}
	var stored any = reply
	if strings.TrimSpace(reply) == "" || strings.TrimSpace(reply) == noReply {
		stored = nil
	}
	d.db.Exec("UPDATE messages SET reply=?, replied_at=?, model=NULLIF(?, ''), usage=NULLIF(?, '') WHERE id=?",
		stored, now(), model, usage, m.ID)
}

// collect reads the turn's notifications until it completes: the last agent message and the tokens.
func (d *codexDriver) collect(turnID string) (reply, usage, failure string) {
	deadline := time.After(codexTurnMax)
	for {
		select {
		case <-deadline:
			d.rpc.call("turn/interrupt", map[string]any{"threadId": d.thread, "turnId": turnID}, 10*time.Second, nil)
			return reply, usage, "turn took longer than " + codexTurnMax.String()
		case <-d.rpc.done:
			return reply, usage, "codex app-server exited"
		case n := <-d.rpc.notes:
			var p struct {
				TurnID string `json:"turnId"`
				Item   struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"item"`
				TokenUsage struct {
					Last struct {
						InputTokens           int64 `json:"inputTokens"`
						CachedInputTokens     int64 `json:"cachedInputTokens"`
						CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
						OutputTokens          int64 `json:"outputTokens"`
						ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
					} `json:"last"`
				} `json:"tokenUsage"`
				Turn struct {
					ID     string `json:"id"`
					Status string `json:"status"`
					Error  *struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"turn"`
			}
			json.Unmarshal(n.Params, &p)
			switch n.Method {
			case "item/completed":
				if p.TurnID == turnID && p.Item.Type == "agentMessage" {
					reply = p.Item.Text
				}
			case "thread/tokenUsage/updated":
				if p.TurnID == turnID {
					t := p.TokenUsage.Last
					data, _ := json.Marshal(map[string]int64{"input": t.InputTokens - t.CachedInputTokens, "output": t.OutputTokens,
						"cache_read": t.CachedInputTokens, "cache_write": t.CacheWriteInputTokens, "reasoning": t.ReasoningOutputTokens})
					usage = string(data)
				}
			case "turn/completed":
				if p.Turn.ID == turnID {
					if p.Turn.Status != "completed" && p.Turn.Error != nil {
						failure = p.Turn.Error.Message
					}
					return reply, usage, failure
				}
			}
		}
	}
}

// clear starts a new, empty thread (the API's «cancella chat»).
func (d *codexDriver) clear() (string, int) {
	if d.busy.Load() {
		return "busy", 409
	}
	result, code := "cleared", 200
	d.do(func(d *codexDriver) {
		if err := d.connect(); err != nil {
			result, code = "codex: "+err.Error(), 500
			return
		}
		if err := d.newThread(); err != nil {
			result, code = "codex: "+err.Error(), 500
		}
	})
	return result, code
}

// setModel stores the model and the effort for the next turns.
func (d *codexDriver) setModel(model, effort string) (map[string]string, int) {
	result := map[string]string{}
	if model != "" {
		putMeta(d.db, "model", model)
		result["model"] = "model " + model + " from the next turn"
	}
	if effort != "" {
		putMeta(d.db, "effort", effort)
		result["effort"] = "effort " + effort + " from the next turn"
	}
	result["session"] = apiSession(d.config, d.db)
	return result, 200
}

func (d *codexDriver) state() (open, listening bool) {
	return d.ready.Load(), d.ready.Load() && !d.busy.Load()
}
