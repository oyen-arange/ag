// Package storage persists chat sessions, token/cost usage and long-term
// memory in a single SQLite file (pure Go driver, no CGO).
package storage

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	_ "modernc.org/sqlite"

	"github.com/nusagent/nusagent/internal/llm"
)

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

// Session is a saved conversation.
type Session struct {
	ID        int64
	Title     string
	Cwd       string
	UpdatedAt time.Time
	Messages  int
}

// UsageRecord is one LLM call's token usage and estimated cost.
type UsageRecord struct {
	SessionID  int64
	Provider   string
	Model      string
	Prompt     int
	Completion int
	Total      int
	Cost       float64
}

// UsageRow is an aggregated usage line.
type UsageRow struct {
	Provider   string
	Model      string
	Calls      int64
	Prompt     int64
	Completion int64
	Total      int64
	Cost       float64
}

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	title      TEXT NOT NULL DEFAULT '',
	cwd        TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id INTEGER NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	seq        INTEGER NOT NULL,
	data       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, seq);
CREATE TABLE IF NOT EXISTS usage (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	ts         INTEGER NOT NULL,
	session_id INTEGER NOT NULL DEFAULT 0,
	provider   TEXT NOT NULL,
	model      TEXT NOT NULL,
	prompt     INTEGER NOT NULL,
	completion INTEGER NOT NULL,
	total      INTEGER NOT NULL,
	cost       REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_ts ON usage(ts);
CREATE TABLE IF NOT EXISTS memory (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	text       TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
`

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init database: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// CreateSession starts a new, empty session.
func (s *Store) CreateSession(title, cwd string) (int64, error) {
	now := time.Now().Unix()
	res, err := s.db.Exec(`INSERT INTO sessions(title, cwd, created_at, updated_at) VALUES(?,?,?,?)`, title, cwd, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AppendMessage stores a message at the end of a session. The first user
// message becomes the session title.
func (s *Store) AppendMessage(sessionID int64, m llm.Message) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO messages(session_id, seq, data)
		VALUES(?, (SELECT COALESCE(MAX(seq),0)+1 FROM messages WHERE session_id=?), ?)`,
		sessionID, sessionID, string(data))
	if err != nil {
		return err
	}
	if m.Role == "user" {
		title := strings.Join(strings.Fields(m.Content), " ")
		if r := []rune(title); len(r) > 70 {
			title = string(r[:70]) + "…"
		}
		s.db.Exec(`UPDATE sessions SET title=? WHERE id=? AND title=''`, title, sessionID)
	}
	_, err = s.db.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, time.Now().Unix(), sessionID)
	return err
}

// LoadMessages returns all messages of a session in order.
func (s *Store) LoadMessages(sessionID int64) ([]llm.Message, error) {
	rows, err := s.db.Query(`SELECT data FROM messages WHERE session_id=? ORDER BY seq`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []llm.Message
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var m llm.Message
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListSessions returns the most recently updated non-empty sessions.
func (s *Store) ListSessions(limit int) ([]Session, error) {
	rows, err := s.db.Query(`
		SELECT s.id, s.title, s.cwd, s.updated_at, COUNT(m.id)
		FROM sessions s JOIN messages m ON m.session_id = s.id
		GROUP BY s.id ORDER BY s.updated_at DESC, s.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var x Session
		var ts int64
		if err := rows.Scan(&x.ID, &x.Title, &x.Cwd, &ts, &x.Messages); err != nil {
			return nil, err
		}
		x.UpdatedAt = time.Unix(ts, 0)
		out = append(out, x)
	}
	return out, rows.Err()
}

// LastSession returns the newest non-empty session for a directory.
func (s *Store) LastSession(cwd string) (int64, bool) {
	var id int64
	err := s.db.QueryRow(`
		SELECT s.id FROM sessions s JOIN messages m ON m.session_id = s.id
		WHERE s.cwd = ? GROUP BY s.id ORDER BY s.updated_at DESC, s.id DESC LIMIT 1`, cwd).Scan(&id)
	return id, err == nil
}

// RecordUsage stores one usage record.
func (s *Store) RecordUsage(r UsageRecord) error {
	_, err := s.db.Exec(`INSERT INTO usage(ts, session_id, provider, model, prompt, completion, total, cost)
		VALUES(?,?,?,?,?,?,?,?)`,
		time.Now().Unix(), r.SessionID, r.Provider, r.Model, r.Prompt, r.Completion, r.Total, r.Cost)
	return err
}

// UsageRows aggregates usage since the given time, grouped by provider+model.
func (s *Store) UsageRows(since time.Time) ([]UsageRow, error) {
	rows, err := s.db.Query(`
		SELECT provider, model, COUNT(*), SUM(prompt), SUM(completion), SUM(total), SUM(cost)
		FROM usage WHERE ts >= ?
		GROUP BY provider, model ORDER BY SUM(cost) DESC, SUM(total) DESC`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.Provider, &r.Model, &r.Calls, &r.Prompt, &r.Completion, &r.Total, &r.Cost); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UsageReport renders usage tables for today, this month and all time, plus a
// per-provider breakdown for the month.
func (s *Store) UsageReport() (string, error) {
	now := time.Now()
	startDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	startMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())

	var b strings.Builder
	periods := []struct {
		title string
		since time.Time
	}{
		{"Today", startDay},
		{"This month", startMonth},
		{"All time", time.Unix(0, 0)},
	}
	for _, p := range periods {
		rows, err := s.UsageRows(p.since)
		if err != nil {
			return "", err
		}
		b.WriteString(p.title + "\n")
		b.WriteString(renderUsageTable(rows))
		b.WriteString("\n")
	}

	rows, err := s.UsageRows(startMonth)
	if err != nil {
		return "", err
	}
	byProv := map[string]*UsageRow{}
	var order []string
	for _, r := range rows {
		a, ok := byProv[r.Provider]
		if !ok {
			a = &UsageRow{Provider: r.Provider, Model: "*"}
			byProv[r.Provider] = a
			order = append(order, r.Provider)
		}
		a.Calls += r.Calls
		a.Prompt += r.Prompt
		a.Completion += r.Completion
		a.Total += r.Total
		a.Cost += r.Cost
	}
	agg := make([]UsageRow, 0, len(order))
	for _, k := range order {
		agg = append(agg, *byProv[k])
	}
	b.WriteString("This month, per provider\n")
	b.WriteString(renderUsageTable(agg))
	b.WriteString("\nCosts are estimates from public list prices (override in config.json → \"pricing\"). Local/unknown models count as $0.\n")
	return b.String(), nil
}

func renderUsageTable(rows []UsageRow) string {
	if len(rows) == 0 {
		return "  (no usage yet)\n"
	}
	var buf bytes.Buffer
	w := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  PROVIDER\tMODEL\tCALLS\tPROMPT\tCOMPLETION\tTOTAL\tCOST (USD)")
	var tot UsageRow
	for _, r := range rows {
		fmt.Fprintf(w, "  %s\t%s\t%d\t%s\t%s\t%s\t$%.4f\n", r.Provider, r.Model, r.Calls,
			FormatTokens(r.Prompt), FormatTokens(r.Completion), FormatTokens(r.Total), r.Cost)
		tot.Calls += r.Calls
		tot.Prompt += r.Prompt
		tot.Completion += r.Completion
		tot.Total += r.Total
		tot.Cost += r.Cost
	}
	fmt.Fprintf(w, "  TOTAL\t\t%d\t%s\t%s\t%s\t$%.4f\n", tot.Calls,
		FormatTokens(tot.Prompt), FormatTokens(tot.Completion), FormatTokens(tot.Total), tot.Cost)
	w.Flush()
	return buf.String()
}

// FormatTokens renders a token count compactly (950, 12.4k, 1.2M).
func FormatTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	}
	return fmt.Sprintf("%d", n)
}

// AddMemory stores a long-term memory note (injected into every new session).
func (s *Store) AddMemory(text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("empty memory")
	}
	_, err := s.db.Exec(`INSERT INTO memory(text, created_at) VALUES(?,?)`, text, time.Now().Unix())
	return err
}

// Memories returns the newest memory notes (oldest first).
func (s *Store) Memories(limit int) ([]string, error) {
	rows, err := s.db.Query(`SELECT text FROM (SELECT id, text FROM memory ORDER BY id DESC LIMIT ?) ORDER BY id`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
