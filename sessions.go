package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
)

type object = map[string]any

type session struct {
	ID          string  `json:"session_id"`
	Model       string  `json:"model"`
	Effort      string  `json:"effort,omitempty"`
	Updated     float64 `json:"updated_at"`
	State       string  `json:"status"`
	cwd, system string
	started     bool
}

type turnMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	Attachment string `json:"attachment,omitempty"`
}

func digest(key string) []byte {
	d := sha256.Sum256([]byte(key))
	return d[:]
}

func credential(r *http.Request) string {
	a, b := r.Header.Get("Authorization"), r.Header.Get("X-Api-Key")
	if a != "" {
		if b != "" || !strings.HasPrefix(a, "Bearer ") {
			return ""
		}
		return strings.TrimSpace(strings.TrimPrefix(a, "Bearer "))
	}
	return b
}

func (s *server) master(key string) bool {
	return key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(s.config.Token)) == 1
}

func sessionKeyCommand(db *store, args []string) (any, error) {
	if len(args) != 2 || (args[0] != "rotate" && args[0] != "revoke") {
		return nil, errorf("use session-key rotate|revoke UUID")
	}
	id, ok := normalUUID(args[1])
	if !ok {
		return nil, errorf("invalid UUID")
	}
	result := object{"session_id": id, "action": args[0]}
	var hash []byte
	if args[0] == "rotate" {
		key := "sk-session-" + randomHex(32)
		hash = digest(key)
		result["session_key"] = key
	}
	res, err := db.Exec("UPDATE api_sessions SET digest=? WHERE id=?", hash, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, errorf("unknown managed session")
	}
	return result, nil
}

func (s *server) createSession(c *session, replaceID, key string) (string, error) {
	c.ID, c.Updated, c.State, c.started = newUUID(), now(), "closed", false
	fresh := "sk-session-" + randomHex(32)
	err := s.db.tx(func(q Q) error {
		if replaceID != "" {
			res, err := q.Exec("DELETE FROM api_sessions WHERE id=? AND digest=?", replaceID, digest(key))
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return sql.ErrNoRows
			}
			if _, err = q.Exec("DELETE FROM api_history WHERE session=?", replaceID); err != nil {
				return err
			}
		}
		_, err := q.Exec("INSERT INTO api_sessions(id,digest,model,effort,cwd,system,updated) VALUES(?,?,?,?,?,?,?)", c.ID, digest(fresh), c.Model, c.Effort, c.cwd, c.system, c.Updated)
		return err
	})
	return fresh, err
}

func (s *server) lookup(id, key string) (session, error) {
	c := session{ID: id}
	if !strings.HasPrefix(key, "sk-session-") {
		return c, sql.ErrNoRows
	}
	var stored []byte
	err := s.db.QueryRow("SELECT digest,model,effort,cwd,system,updated,started FROM api_sessions WHERE id=?", id).Scan(&stored, &c.Model, &c.Effort, &c.cwd, &c.system, &c.Updated, &c.started)
	if err == nil && subtle.ConstantTimeCompare(digest(key), stored) != 1 {
		err = sql.ErrNoRows
	}
	return c, err
}

func (s *server) history(id string) ([]turnMessage, error) {
	rows, err := s.db.Query("SELECT role,content,attachment FROM api_history WHERE session=? ORDER BY seq", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []turnMessage{}
	for rows.Next() {
		var m turnMessage
		if err := rows.Scan(&m.Role, &m.Content, &m.Attachment); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

func (s *server) record(id string, items []turnMessage) error {
	return s.db.tx(func(q Q) error {
		for _, m := range items {
			if _, err := q.Exec("INSERT INTO api_history(session,role,content,attachment) VALUES(?,?,?,?)", id, m.Role, m.Content, m.Attachment); err != nil {
				return err
			}
		}
		_, err := q.Exec("UPDATE api_sessions SET updated=?,started=1 WHERE id=?", now(), id)
		return err
	})
}

func (s *server) models(w http.ResponseWriter, r *http.Request) {
	key := credential(r)
	if !s.master(key) {
		var one int
		if s.db.QueryRow("SELECT 1 FROM api_sessions WHERE digest=?", digest(key)).Scan(&one) != nil {
			apiError(w, 401, "authentication_error", "invalid credentials")
			return
		}
	}
	data := []object{}
	for _, name := range []string{"haiku", "sonnet", "opus"} {
		data = append(data, object{"id": name, "object": "model", "created": 0, "owned_by": "anthropic", "type": "model", "display_name": name})
	}
	reply(w, 200, object{"object": "list", "data": data, "has_more": false, "first_id": "haiku", "last_id": "opus"})
}

func (s *server) sessions(w http.ResponseWriter, r *http.Request) {
	if !s.master(credential(r)) {
		apiError(w, 401, "authentication_error", "bridge token required")
		return
	}
	if r.Method == "POST" {
		var req completionRequest
		if err := decodeRequest(w, r, &req); err != nil || len(req.Messages) > 0 || req.SessionID != "" || r.Header.Get("X-Session-Id") != "" || req.Stream || req.StreamOptions != nil || req.MaxTokens != 0 || req.MaxCompletion != 0 {
			apiError(w, 400, "invalid_request_error", "provide session settings only")
			return
		}
		settings, err := req.settings(s.config)
		if err != nil {
			apiError(w, 400, "invalid_request_error", err.Error())
			return
		}
		s.created(w, &settings, "", "")
		return
	}
	rows, err := s.db.Query("SELECT id,model,effort,updated,digest IS NULL FROM api_sessions ORDER BY updated DESC")
	if err != nil {
		storeError(w)
		return
	}
	defer rows.Close()
	list := []session{}
	for rows.Next() {
		var c session
		var revoked bool
		if rows.Scan(&c.ID, &c.Model, &c.Effort, &c.Updated, &revoked) != nil {
			storeError(w)
			return
		}
		c.State = s.pool.status(c.ID)
		if revoked {
			c.State = "revoked"
		}
		list = append(list, c)
	}
	if rows.Err() != nil {
		storeError(w)
		return
	}
	reply(w, 200, object{"data": list})
}

func storeError(w http.ResponseWriter) { apiError(w, 500, "api_error", "session storage error") }
func unknown(w http.ResponseWriter)    { apiError(w, 404, "not_found_error", "session unavailable") }

func (s *server) created(w http.ResponseWriter, c *session, old, key string) {
	fresh, err := s.createSession(c, old, key)
	if errors.Is(err, sql.ErrNoRows) {
		unknown(w)
		return
	}
	if err != nil {
		storeError(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Session-Id", c.ID)
	reply(w, 201, object{"session_id": c.ID, "session_key": fresh, "model": c.Model, "status": c.State})
}

func (s *server) sessionAction(w http.ResponseWriter, r *http.Request) {
	id, key := r.PathValue("id"), credential(r)
	if header := r.Header.Get("X-Session-Id"); header != "" && header != id {
		apiError(w, 400, "invalid_request_error", "conflicting session IDs")
		return
	}
	c, err := s.lookup(id, key)
	if err != nil {
		unknown(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Session-Id", id)
	if r.Method == "GET" {
		if strings.HasSuffix(r.URL.Path, "/messages") {
			history, err := s.history(id)
			if err != nil {
				storeError(w)
				return
			}
			reply(w, 200, object{"session_id": id, "messages": history})
			return
		}
	} else if r.PathValue("action") == "stop" {
		s.pool.stop(id)
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		ctx, leave := s.pool.enter(ctx, id, false)
		if leave == nil {
			apiError(w, 409, "conflict_error", "session busy")
			return
		}
		defer leave()
		c, err = s.lookup(id, key)
		if err != nil {
			unknown(w)
			return
		}
		switch r.PathValue("action") {
		case "close":
			s.pool.closeIdle(id, time.Time{})
		case "clear":
			s.pool.closeIdle(id, time.Time{})
			s.created(w, &c, id, key)
			return
		case "resume":
			proc, err := s.worker(ctx, c, -1)
			if err != nil {
				apiError(w, 502, "api_error", "cannot start Claude Code")
				return
			}
			s.pool.put(proc)
		default:
			unknown(w)
			return
		}
		c.State = "closed"
		if r.PathValue("action") == "resume" {
			c.State = "open"
		}
		reply(w, 200, c)
		return
	}
	c.State = s.pool.status(id)
	reply(w, 200, c)
}

func apiError(w http.ResponseWriter, code int, kind, msg string) {
	reply(w, code, object{"type": "error", "error": object{"type": kind, "message": msg}})
}

func (s *server) watchKey(ctx context.Context, cancel context.CancelFunc, id, key string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	expected := digest(key)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var stored []byte
			err := s.db.QueryRowContext(ctx, "SELECT digest FROM api_sessions WHERE id=?", id).Scan(&stored)
			if err != nil || subtle.ConstantTimeCompare(stored, expected) != 1 {
				cancel()
				return
			}
		}
	}
}
