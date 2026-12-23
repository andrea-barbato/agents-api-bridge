package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/andrea-barbato/agents-api-bridge/internal/claudecmd"
)

type claudeProcess struct {
	id         string
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *os.File
	decoder    *json.Decoder
	done       chan struct{}
	expiry     *time.Timer
	last       time.Time
	maxTokens  int
	promptFile string
}

func (p *claudeProcess) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *claudeProcess) interrupt() {
	if p.alive() {
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	}
	p.stdout.Close()
}

func (p *claudeProcess) close() {
	p.stdin.Close()
	p.stdout.Close()
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
	}
	if p.promptFile != "" {
		os.Remove(p.promptFile)
	}
}

func (s *server) worker(ctx context.Context, c session, maxTokens int) (*claudeProcess, error) {
	p, err := s.pool.take(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	if p != nil {
		if p.alive() && (maxTokens < 0 || p.maxTokens == maxTokens) {
			return p, nil
		}
		p.close()
	}
	p, err = startClaude(ctx, s.config, c, max(0, maxTokens))
	if err != nil {
		s.pool.put(nil)
	}
	return p, err
}

func startClaude(ctx context.Context, config Config, c session, maxTokens int) (*claudeProcess, error) {
	if liveSessionFn(c.ID, config.ClaudeHome) != nil {
		return nil, errorf("session is open in another terminal")
	}
	command, err := claudecmd.Selected(homeDir(), findClaude(config.ClaudeHome))
	if err != nil {
		return nil, errorf("check the Claude installation and selected subscription")
	}
	// Replayed input UUIDs acknowledge each submitted turn. Ignore events from
	// background tasks until Claude acknowledges this request on the same pipe.
	args := append(command[1:], "-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages", "--replay-user-messages", "--permission-mode", "dontAsk", "--model", c.Model)
	if c.started || hasTranscript(c.ID, config.ClaudeHome) {
		args = append(args, "--resume", c.ID)
	} else {
		args = append(args, "--session-id", c.ID)
	}
	if c.Effort != "" {
		args = append(args, "--effort", c.Effort)
	}
	p := &claudeProcess{id: c.ID, maxTokens: maxTokens, done: make(chan struct{})}
	if c.system != "" {
		// Avoid exposing prompts in the process list.
		p.promptFile = filepath.Join(config.dir, "system-"+c.ID+".txt")
		if err := writeFileAtomic(p.promptFile, []byte(c.system), 0600); err != nil {
			return nil, err
		}
		defer func() {
			if p.cmd == nil {
				os.Remove(p.promptFile)
			}
		}()
		args = append(args, "--system-prompt-file", p.promptFile)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(command[0], args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Dir = c.cwd
	cmd.Env = cmd.Environ()
	if config.ClaudeHome != "" {
		cmd.Env = append(cmd.Env, "CLAUDE_CONFIG_DIR="+config.ClaudeHome)
	}
	if maxTokens > 0 {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS="+strconv.Itoa(maxTokens))
	}
	// Own the read end so Wait can reap an idle child without racing the decoder.
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer write.Close()
	cmd.Stdout = write
	p.stdin, err = cmd.StdinPipe()
	if err != nil {
		read.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		read.Close()
		p.stdin.Close()
		return nil, err
	}
	p.cmd, p.stdout, p.decoder = cmd, read, json.NewDecoder(read)
	go func() { cmd.Wait(); close(p.done) }()
	return p, nil
}

func (s *server) claudeInput(m *incoming, uuid string) (object, error) {
	var content []any
	for i, data := range m.images {
		kind := m.imageExts[i]
		if kind == "jpg" {
			kind = "jpeg"
		}
		content = append(content, object{"type": "image", "source": object{"type": "base64", "media_type": "image/" + kind, "data": base64.StdEncoding.EncodeToString(data)}})
	}
	text := m.text
	if m.file != nil {
		dir, err := privateDir(s.config.mediaDir())
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, uuid+"-"+safeName(m.fileName))
		if err = os.WriteFile(path, m.file, 0600); err != nil {
			return nil, err
		}
		text = modelText(m, []string{path}, "claude")
	}
	if text != "" {
		content = append(content, object{"type": "text", "text": text})
	}
	return object{"type": "user", "uuid": uuid, "message": object{"role": "user", "content": content}}, nil
}

type claudeFrame struct {
	Type, Subtype, UUID string
	Session             string `json:"session_id"`
	Parent              string `json:"parent_tool_use_id"`
	Event               struct {
		Type    string
		Message struct {
			Model string
			Usage tokenUsage
		}
		Delta struct{ Type, Text string }
	}
	IsError bool `json:"is_error"`
	Result  string
	Usage   tokenUsage
	Stop    string `json:"stop_reason"`
}

func (p *claudeProcess) turn(ctx context.Context, input object, out *messageOutput) (string, error) {
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		p.interrupt()
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
			syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		}
		close(stopped)
	})
	defer func() {
		if !stop() {
			<-stopped
		}
	}()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := json.NewEncoder(p.stdin).Encode(input); err != nil {
		return "", err
	}
	acknowledged := false
	for {
		var frame claudeFrame
		if err := p.decoder.Decode(&frame); err != nil {
			return "", err
		}
		if frame.Parent != "" {
			continue
		}
		if frame.Session != "" && frame.Session != p.id {
			return "", errors.New("mismatched Claude session")
		}
		if frame.Type == "user" && frame.UUID == input["uuid"] {
			acknowledged = true
		}
		if frame.Type == "result" && frame.IsError {
			return "", errors.New("Claude turn failed")
		}
		if !acknowledged {
			continue
		}
		switch frame.Type {
		case "stream_event":
			e := frame.Event
			if e.Type == "message_start" && out.text.Len() == 0 {
				out.model = orDefault(e.Message.Model, out.model)
				out.usage = e.Message.Usage
			}
			if e.Type == "content_block_delta" && e.Delta.Type == "text_delta" {
				if err := out.delta(e.Delta.Text); err != nil {
					return "", err
				}
			}
		case "result":
			if frame.Subtype != "" && frame.Subtype != "success" {
				return "", errors.New("unsuccessful Claude turn")
			}
			out.usage = frame.Usage
			if out.text.Len() == 0 && frame.Result != "" {
				if err := out.delta(frame.Result); err != nil {
					return "", err
				}
			}
			return orDefault(frame.Stop, "end_turn"), nil
		}
	}
}
