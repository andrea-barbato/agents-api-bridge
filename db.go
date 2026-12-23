package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// store is <dir>/messages.sqlite3: one connection, write transactions taken IMMEDIATE so the server and
// the hooks (separate processes) never deadlock.
type store struct{ *sql.DB }

// Q runs statements on the database or inside one of its transactions.
type Q interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// messages.status: ready (waiting for the session), claim-… (being taken by a waiter), delivered (the
// model has it). replied_at closes a message: reply NULL means the turn ended without one (NO_REPLY).
const schema = `
CREATE TABLE IF NOT EXISTS api_sessions (
    id TEXT PRIMARY KEY, digest BLOB, model TEXT NOT NULL, effort TEXT NOT NULL,
    cwd TEXT NOT NULL, system TEXT NOT NULL, updated REAL NOT NULL, started INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS api_history (
    seq INTEGER PRIMARY KEY, session TEXT NOT NULL, role TEXT NOT NULL, content TEXT NOT NULL,
    attachment TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS api_turns ON api_history(session, seq);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session TEXT NOT NULL,
    client TEXT NOT NULL,
    text TEXT NOT NULL,
    media_path TEXT,
    status TEXT NOT NULL DEFAULT 'ready',
    token TEXT,
    received_at REAL NOT NULL,
    delivered_at REAL,
    replied_at REAL,
    reply TEXT,
    model TEXT,
    usage TEXT);
CREATE INDEX IF NOT EXISTS messages_open ON messages (session, status);
`

func openStore(dir string) (*store, error) {
	if _, err := privateDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "messages.sqlite3")
	handle, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(wal)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	handle.SetMaxOpenConns(1)
	s := &store{handle}
	if _, err := s.Exec(schema); err != nil {
		s.Close()
		return nil, err
	}
	// Columns added after 0.1.0.
	for _, column := range []string{"model", "usage"} {
		var n int
		s.QueryRow("SELECT count(*) FROM pragma_table_info('messages') WHERE name=?", column).Scan(&n)
		if n == 0 {
			if _, err := s.Exec("ALTER TABLE messages ADD COLUMN " + column + " TEXT"); err != nil {
				s.Close()
				return nil, err
			}
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// tx commits on success and rolls back on error.
func (s *store) tx(block func(q Q) error) error {
	tx, err := s.Begin()
	if err != nil {
		return err
	}
	if err := block(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func getMeta(q Q, key string) string {
	var value string
	if q.QueryRow("SELECT value FROM meta WHERE key=?", key).Scan(&value) != nil {
		return ""
	}
	return value
}

func putMeta(q Q, key, value string) error {
	_, err := q.Exec("INSERT OR REPLACE INTO meta VALUES (?, ?)", key, value)
	return err
}

// readOnlyMeta reads one value without opening the database for writing: the hooks run at every
// SessionStart and Stop in the agent's folder and must stay cheap. "" when there is no database yet.
func readOnlyMeta(dir, key string) string {
	path := filepath.Join(dir, "messages.sqlite3")
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	handle, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return ""
	}
	defer handle.Close()
	return getMeta(handle, key)
}

type message struct {
	ID          int64
	Session     string
	Client      string
	Text        string
	MediaPath   string
	Status      string
	Token       string
	ReceivedAt  float64
	DeliveredAt sql.NullFloat64
	RepliedAt   sql.NullFloat64
	Reply       sql.NullString
	Model       string
	Usage       string
}

const messageColumns = "id, session, client, text, COALESCE(media_path, ''), status, COALESCE(token, ''), received_at, delivered_at, replied_at, reply, COALESCE(model, ''), COALESCE(usage, '')"

func scanMessage(scan func(dest ...any) error) (message, error) {
	var m message
	err := scan(&m.ID, &m.Session, &m.Client, &m.Text, &m.MediaPath, &m.Status, &m.Token, &m.ReceivedAt,
		&m.DeliveredAt, &m.RepliedAt, &m.Reply, &m.Model, &m.Usage)
	return m, err
}

func (s *store) message(id int64) (*message, error) {
	m, err := scanMessage(s.QueryRow("SELECT "+messageColumns+" FROM messages WHERE id=?", id).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func queryMessages(q Q, query string, args ...any) ([]message, error) {
	rows, err := q.Query("SELECT "+messageColumns+" FROM messages WHERE "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []message
	for rows.Next() {
		m, err := scanMessage(rows.Scan)
		if err != nil {
			return nil, err
		}
		found = append(found, m)
	}
	return found, rows.Err()
}

// hasReady is the waiter's cheap check, a read with no write lock, made several times a second.
func (s *store) hasReady(session string) bool {
	var one int
	return s.QueryRow("SELECT 1 FROM messages WHERE session=? AND status='ready' LIMIT 1", session).Scan(&one) == nil
}

// claim atomically takes the session's ready messages (two waiters never deliver the same one) and gives
// each a fresh token: the reply hook tells our delivery marker from text pasted into a message.
func (s *store) claim(session string) ([]message, error) {
	claim := fmt.Sprintf("claim-%d-%d", os.Getpid(), time.Now().UnixNano())
	var claimed []message
	err := s.tx(func(q Q) error {
		if _, err := q.Exec("UPDATE messages SET status=? WHERE status='ready' AND session=?", claim, session); err != nil {
			return err
		}
		if _, err := q.Exec("UPDATE messages SET token=lower(hex(randomblob(16))), delivered_at=? WHERE status=?", now(), claim); err != nil {
			return err
		}
		var err error
		if claimed, err = queryMessages(q, "status=? ORDER BY id", claim); err != nil {
			return err
		}
		_, err = q.Exec("UPDATE messages SET status='delivered' WHERE status=?", claim)
		return err
	})
	return claimed, err
}

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }
