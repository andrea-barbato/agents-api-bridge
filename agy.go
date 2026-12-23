package main

// Antigravity CLI (agy) behind the same API (config "agent": "agy"). Like Codex, no hooks and no tmux: the
// service runs `agy --input-format stream-json --output-format stream-json` in the agent's folder and keeps
// it warm. Each message is one turn ({"event":"user","message":{"content": …}} on stdin); the turn's
// "result" event carries the reply and the session's cumulative tokens (the turn's are the difference). The
// session id is agy's conversation id. /clear and /model restart the process: a new conversation, with the
// new --model and --effort.

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

// agyCommand: the media folder joins the workspace (--add-dir): headless agy cannot ask for the read_file
// permission outside it, and with stdin open it waits for an answer that never comes.
var agyCommand = func(cwd, media, model, effort string) *exec.Cmd {
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json", "--add-dir", media}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	cmd := exec.Command(which("agy", homeDir()+"/.local/bin/agy", "/usr/local/bin/agy", "/opt/homebrew/bin/agy"), args...)
	cmd.Dir = cwd
	return cmd
}

type agyEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Result         *struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Response       string `json:"response"`
		Error          string `json:"error"`
		Usage          struct {
			InputTokens     int64 `json:"input_tokens"`
			OutputTokens    int64 `json:"output_tokens"`
			ThinkingTokens  int64 `json:"thinking_tokens"`
			CacheReadTokens int64 `json:"cache_read_tokens"`
		} `json:"usage"`
	} `json:"result"`
}

// agyDriver serves the queue with agy; ops run on its goroutine, like codexDriver's.
type agyDriver struct {
	config  Config
	db      *store
	ops     chan func(*agyDriver)
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	events  chan agyEvent
	done    chan struct{}
	session string
	last    agyEvent // the previous result: usage is cumulative over the conversation
	busy    atomic.Bool
	ready   atomic.Bool
}

func newAgyDriver(config Config, db *store) *agyDriver {
	return &agyDriver{config: config, db: db, ops: make(chan func(*agyDriver), 4)}
}

func (d *agyDriver) do(op func(*agyDriver)) {
	done := make(chan struct{})
	d.ops <- func(d *agyDriver) { op(d); close(done) }
	<-done
}

func (d *agyDriver) alive() bool {
	if d.done == nil {
		return false
	}
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

func (d *agyDriver) stopProcess() {
	if d.cmd == nil {
		return
	}
	d.stdin.Close()
	if d.cmd.Process != nil {
		d.cmd.Process.Kill()
	}
	d.cmd.Wait()
	d.cmd, d.done = nil, nil
}

// start runs agy with the stored model and effort; its conversation becomes the API session at the first
// result (agy says its id only then, in init and result events).
func (d *agyDriver) start() error {
	if d.alive() {
		return nil
	}
	d.stopProcess()
	model := orDefault(getMeta(d.db, "model"), d.config.Model)
	cmd := agyCommand(d.config.Cwd, d.config.mediaDir(), model, getMeta(d.db, "effort"))
	if cmd.Path == "" {
		return errors.New("agy not found")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	d.cmd, d.stdin, d.events, d.done, d.last = cmd, stdin, make(chan agyEvent, 64), make(chan struct{}), agyEvent{}
	events, done := d.events, d.done
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1<<20), 64<<20)
		for scanner.Scan() {
			var e agyEvent
			if json.Unmarshal(scanner.Bytes(), &e) == nil && (e.Event == "init" || e.Event == "result") {
				events <- e
			}
		}
	}()
	return nil
}

func (d *agyDriver) run(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			d.stopProcess()
			return
		case op := <-d.ops:
			op(d)
			continue
		case <-time.After(hookPoll):
		}
		session := apiSession(d.config, d.db)
		d.ready.Store(true)
		if !d.db.hasReady(session) {
			continue
		}
		if err := d.start(); err != nil {
			d.ready.Store(false)
			hookLog(d.config.dir, "agy: "+err.Error())
			sleepFn(5 * time.Second)
			continue
		}
		messages, err := d.db.claim(session)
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

func (d *agyDriver) turn(m message) {
	line, _ := json.Marshal(map[string]any{"event": "user", "message": map[string]any{"content": m.Text}})
	reply, usage, model, failure := "", "", orDefault(getMeta(d.db, "model"), d.config.Model), ""
	if _, err := d.stdin.Write(append(line, '\n')); err != nil {
		failure = err.Error()
	} else {
		deadline := time.After(codexTurnMax)
	wait:
		for {
			select {
			case <-deadline:
				failure = "turn took longer than " + codexTurnMax.String()
				d.stopProcess()
				break wait
			case <-d.done:
				failure = "agy exited"
				break wait
			case e := <-d.events:
				if e.Event != "result" || e.Result == nil {
					continue
				}
				r := e.Result
				if r.Status != "SUCCESS" {
					failure = r.Error
				}
				reply = r.Response
				u, p := r.Usage, d.last.Result
				turn := map[string]int64{"input": u.InputTokens, "output": u.OutputTokens, "cache_read": u.CacheReadTokens, "reasoning": u.ThinkingTokens}
				if p != nil {
					turn = map[string]int64{"input": u.InputTokens - p.Usage.InputTokens, "output": u.OutputTokens - p.Usage.OutputTokens,
						"cache_read": u.CacheReadTokens - p.Usage.CacheReadTokens, "reasoning": u.ThinkingTokens - p.Usage.ThinkingTokens}
				}
				data, _ := json.Marshal(turn)
				usage = string(data)
				d.last = e
				// the conversation becomes the API session (its id is known only now); queued messages follow it
				if r.ConversationID != "" && r.ConversationID != apiSession(d.config, d.db) {
					old := apiSession(d.config, d.db)
					d.db.tx(func(q Q) error {
						putMeta(q, "session_live", r.ConversationID)
						_, err := q.Exec("UPDATE messages SET session=? WHERE session=? AND (status='ready' OR id=?)", r.ConversationID, old, m.ID)
						return err
					})
				}
				break wait
			}
		}
	}
	if failure != "" {
		hookLog(d.config.dir, "agy turn: "+failure)
	}
	var stored any = reply
	if strings.TrimSpace(reply) == "" || strings.TrimSpace(reply) == noReply {
		stored = nil
	}
	d.db.Exec("UPDATE messages SET reply=?, replied_at=?, model=NULLIF(?, ''), usage=NULLIF(?, '') WHERE id=?", stored, now(), model, usage, m.ID)
}

// clear: a new conversation (the process restarts at the next message).
func (d *agyDriver) clear() (string, int) {
	if d.busy.Load() {
		return "busy", 409
	}
	d.do(func(d *agyDriver) {
		d.stopProcess()
		fresh := newUUID() // placeholder until agy names the new conversation
		old := apiSession(d.config, d.db)
		d.db.tx(func(q Q) error {
			putMeta(q, "session_live", fresh)
			_, err := q.Exec("UPDATE messages SET session=? WHERE session=? AND status='ready'", fresh, old)
			return err
		})
	})
	return "cleared", 200
}

// setModel: model and effort for the next conversation; the process restarts with them.
func (d *agyDriver) setModel(model, effort string) (map[string]string, int) {
	result := map[string]string{}
	d.do(func(d *agyDriver) {
		if model != "" {
			putMeta(d.db, "model", model)
			result["model"] = "model " + model + " from the next message"
		}
		if effort != "" {
			putMeta(d.db, "effort", effort)
			result["effort"] = "effort " + effort + " from the next message"
		}
		d.stopProcess()
	})
	result["session"] = apiSession(d.config, d.db)
	return result, 200
}

func (d *agyDriver) state() (open, listening bool) {
	return d.ready.Load(), d.ready.Load() && !d.busy.Load()
}
