package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Normalize both wire formats before handing one user turn to Claude Code.
type completionRequest struct {
	Model         string `json:"model"`
	SessionID     string `json:"session_id"`
	MaxTokens     int    `json:"max_tokens"`
	MaxCompletion int    `json:"max_completion_tokens"`
	Stream        bool   `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Effort   string          `json:"effort"`
	System   json.RawMessage `json:"system"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

type inputBlock struct {
	Type   string
	Text   string
	Source *struct {
		Type      string
		MediaType string `json:"media_type"`
		Data      string
	}
	ImageURL *struct{ URL string } `json:"image_url"`
	File     *struct {
		Data string `json:"file_data"`
		Name string `json:"filename"`
	}
}

func decodeRequest(w http.ResponseWriter, r *http.Request, req *completionRequest) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, bodyMax))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || req == nil {
		if err != nil && strings.HasPrefix(err.Error(), "json: unknown field") {
			return errorf("unsupported parameter: %s", err)
		}
		return errorf("invalid JSON request")
	}
	if d.Decode(new(any)) != io.EOF {
		return errorf("expected one request")
	}
	return nil
}

func blocks(raw json.RawMessage) ([]inputBlock, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil && text != "" {
		return []inputBlock{{Type: "text", Text: text}}, nil
	}
	var parts []inputBlock
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return nil, errorf("expected text or content blocks")
	}
	return parts, nil
}

func (req *completionRequest) settings(config Config) (session, error) {
	c := session{Model: orDefault(req.Model, orDefault(config.Model, "sonnet")), Effort: req.Effort, cwd: config.Cwd}
	if !modelName.MatchString(c.Model) || (c.Effort != "" && !modelName.MatchString(c.Effort)) {
		return c, errorf("invalid model or effort")
	}
	var lines []string
	if req.System != nil {
		parts, err := blocks(req.System)
		if err != nil {
			return c, err
		}
		for _, part := range parts {
			if part.Type != "text" || strings.ContainsRune(part.Text, 0) {
				return c, errorf("system must contain text only")
			}
			lines = append(lines, part.Text)
		}
	}
	c.system = strings.Join(lines, "\n\n")
	if len(c.system) > textMax {
		return c, errorf("system prompt too long")
	}
	return c, nil
}

func (b inputBlock) appendMedia(m *incoming) error {
	var enc, mediaType string
	switch {
	case b.Type == "image_url" && b.ImageURL != nil:
		prefix, _, ok := strings.Cut(b.ImageURL.URL, ";base64,")
		if !ok || !strings.HasPrefix(prefix, "data:image/") {
			return errorf("image_url requires a base64 data URL")
		}
		mediaType, enc = strings.TrimPrefix(prefix, "data:"), b.ImageURL.URL
	case (b.Type == "image" || b.Type == "document") && b.Source != nil && b.Source.Type == "base64":
		mediaType, enc = b.Source.MediaType, b.Source.Data
	case b.Type == "file" && b.File != nil:
		enc = b.File.Data
	default:
		return errorf("unsupported block: use text, base64 images or a document")
	}
	data, err := decodeBase64(enc)
	if err != nil || len(data) == 0 {
		return errorf("invalid base64 attachment")
	}
	if b.Type == "image" || b.Type == "image_url" {
		kind := imageKind(data)
		if kind == "jpg" {
			kind = "jpeg"
		}
		if m.file != nil || kind == "" || mediaType != "image/"+kind {
			return errorf("expected JPEG, PNG or WebP images without files")
		}
		m.images = append(m.images, data)
	} else {
		if len(m.images) != 0 || m.file != nil {
			return errorf("send images or one file")
		}
		m.file, m.fileName = data, "document.pdf"
		if b.Type == "file" {
			m.fileName = b.File.Name
		} else if mediaType != "application/pdf" || !bytes.HasPrefix(data, []byte("%PDF-")) {
			return errorf("document requires a base64 PDF")
		}
	}
	return nil
}

func (req *completionRequest) input() (items []turnMessage, last *incoming, err error) {
	var total int
	for i, msg := range req.Messages {
		parts, err := blocks(msg.Content)
		if err != nil {
			return nil, nil, err
		}
		m := &incoming{}
		var texts, hashes []string
		for _, part := range parts {
			if part.Type == "text" {
				texts = append(texts, part.Text)
				continue
			}
			if msg.Role != "user" {
				return nil, nil, errorf("only user messages accept media")
			}
			if err := part.appendMedia(m); err != nil {
				return nil, nil, err
			}
		}
		m.text = strings.Join(texts, "\n")
		if _, err := validateIncoming(m, "app"); err != nil {
			return nil, nil, err
		}
		total += len([]rune(m.text))
		if total > textMax {
			return nil, nil, errorf("conversation too long")
		}
		if msg.Role == "system" || msg.Role == "developer" {
			if i != 0 || req.System != nil {
				return nil, nil, errorf("use one initial system prompt")
			}
			req.System, _ = json.Marshal(m.text)
			continue
		}
		if msg.Role != "user" && msg.Role != "assistant" {
			return nil, nil, errorf("invalid role")
		}
		for _, img := range m.images {
			hashes = append(hashes, fmt.Sprintf("%x", sha256.Sum256(img)))
		}
		if m.file != nil {
			hashes = append(hashes, fmt.Sprintf("%x", sha256.Sum256(m.file)))
		}
		items = append(items, turnMessage{msg.Role, m.text, strings.Join(hashes, ",")})
		last = m
	}
	if len(items) == 0 || items[len(items)-1].Role != "user" {
		return nil, nil, errorf("expected a final user message")
	}
	return items, last, nil
}

func (s *server) completion(w http.ResponseWriter, r *http.Request) {
	// A gateway error can follow a tool invocation. Never encourage an SDK to replay it.
	w.Header().Set("X-Should-Retry", "false")
	out := &messageOutput{w: w, openAI: r.URL.Path == "/v1/chat/completions", created: time.Now().Unix()}
	key := credential(r)
	master := s.master(key)
	if !master && !strings.HasPrefix(key, "sk-session-") {
		out.fail(401, "invalid credentials")
		return
	}
	var req completionRequest
	if err := decodeRequest(w, r, &req); err != nil {
		out.fail(400, err.Error())
		return
	}
	id := req.SessionID
	if header := r.Header.Get("X-Session-Id"); header != "" {
		if id != "" && id != header {
			out.fail(400, "conflicting session IDs")
			return
		}
		id = header
	}
	if id == "" && !master {
		out.fail(401, "bridge token required for new sessions")
		return
	}
	var existing session
	if id != "" {
		var err error
		if existing, err = s.lookup(id, key); err != nil {
			out.fail(404, "session unavailable")
			return
		}
	}
	if req.MaxTokens < 0 || req.MaxCompletion < 0 || (req.MaxTokens != 0 && req.MaxCompletion != 0) || (!out.openAI && req.MaxTokens == 0) {
		out.fail(400, "invalid or missing max_tokens")
		return
	}
	if req.StreamOptions != nil && (!req.Stream || !out.openAI) {
		out.fail(400, "stream_options requires OpenAI streaming")
		return
	}
	items, m, err := req.input()
	if err != nil {
		out.fail(400, err.Error())
		return
	}
	c, err := req.settings(s.config)
	if err != nil {
		out.fail(400, err.Error())
		return
	}
	out.stream = req.Stream
	out.includeUsage = req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	if !existing.started {
		for _, prior := range items[:len(items)-1] {
			if prior.Attachment != "" {
				out.fail(400, "only the last message can introduce media")
				return
			}
		}
	}
	if id == "" {
		out.fresh, err = s.createSession(&c, "", "")
		if err != nil {
			out.fail(500, "cannot create session")
			return
		}
		id, key = c.ID, out.fresh
		if req.Stream {
			w.Header().Set("X-Session-Key", key)
		}
	}
	out.identify(id)
	ctx, cancel := context.WithTimeout(r.Context(), codexTurnMax)
	defer cancel()
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(codexTurnMax + 10*time.Second))
	ctx, leave := s.pool.enter(ctx, id, true)
	if leave == nil {
		out.fail(504, "queue timeout")
		return
	}
	defer leave()
	// Recheck the key and conversation after waiting behind other requests.
	current, err := s.lookup(id, key)
	if err != nil {
		out.fail(404, "session unavailable")
		return
	}
	if (req.Model != "" && current.Model != req.Model) || (req.Effort != "" && current.Effort != req.Effort) || (req.System != nil && current.system != c.system) {
		out.fail(409, "model, effort and system are fixed for a session")
		return
	}
	c = current
	out.model = c.Model
	if len(items) > 1 {
		if c.started {
			prior, err := s.history(id)
			if err != nil {
				out.fail(500, "history unavailable")
				return
			}
			if !slices.Equal(prior, items[:len(items)-1]) {
				out.fail(409, "history diverges from session")
				return
			}
			items = items[len(items)-1:]
		} else {
			// One stdin event per HTTP call. Do not execute historical user turns.
			var prompt strings.Builder
			for _, item := range items {
				fmt.Fprintf(&prompt, "%s: %s\n\n", item.Role, item.Content)
			}
			m.text = prompt.String()
		}
	}
	uuid := newUUID()
	input, err := s.claudeInput(m, uuid)
	if err != nil {
		out.fail(500, "cannot prepare attachment")
		return
	}
	proc, err := s.worker(ctx, c, max(req.MaxTokens, req.MaxCompletion))
	if err != nil {
		switch {
		case ctx.Err() != nil:
			out.fail(504, "session wait interrupted")
		case isUserError(err):
			out.fail(502, err.Error())
		default:
			out.fail(502, "cannot start Claude Code, check CLI, subscription and session")
		}
		return
	}
	defer func() { s.pool.put(proc) }()
	// A session key may have been rotated while waiting for a worker slot.
	if _, err := s.lookup(id, key); err != nil {
		out.fail(404, "session unavailable")
		return
	}
	// Rotation and revocation also work from the offline CLI, so notice
	// changes in SQLite while a long-running turn owns the process.
	go s.watchKey(ctx, cancel, id, key)
	reason, err := proc.turn(ctx, input, out)
	if err != nil || ctx.Err() != nil {
		proc.close()
		proc = nil
		switch ctx.Err() {
		case context.DeadlineExceeded:
			out.fail(504, "turn timed out")
		case context.Canceled:
			out.fail(409, "turn interrupted")
		default:
			out.fail(502, "Claude Code did not complete the turn")
		}
		return
	}
	items = append(items, turnMessage{Role: "assistant", Content: out.text.String()})
	if err := s.record(id, items); err != nil {
		out.fail(500, "cannot save turn")
		return
	}
	out.finish(reason)
}
