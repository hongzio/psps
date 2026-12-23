// Package store is the daemon's durable state: what isolations and agents
// should exist, and every event the agents have produced.
//
// It is the desired state the daemon reconciles toward, not a cache of the
// world. Agent processes and their native session files live in the
// isolation; the store remembers which ones psps owns and how far into each
// agent's shim log it has read.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
)

var ErrNotFound = errors.New("not found")

// ErrConflict refuses what the state now does not allow.
var ErrConflict = errors.New("conflict")

type Isolation struct {
	// ID is what an isolation is to psps, for good: every row that belongs
	// to it names it by ID, and its container, network and volumes are
	// named after it. Name is what people call it, and can change.
	ID        string `json:"id"`
	Name      string `json:"name"`
	Container string `json:"container"`
	Image     string `json:"image"`
	CPUs      int    `json:"cpus,omitempty"`
	Memory    string `json:"memory,omitempty"`
	// Swap is the size of the swap file the VM gets, like 8G; "" is none.
	Swap string `json:"swap,omitempty"`
	// Disk is the most its home volume holds (/tmp and /var/tmp are on it
	// too), like 100G; "" is no limit
	// but the volume's own size. Nothing is set aside for it: the volume
	// is a sparse file, so the Mac holds only what is written.
	Disk string `json:"disk,omitempty"`
	// Network is the isolation's own container network; "" is the shared
	// default network an isolation created before the fence existed is on.
	Network string `json:"network,omitempty"`
	// Fence is "on" (the default: agents start only behind a verified
	// fence) or "off" (the user chose to let this isolation reach the Mac
	// and the LAN).
	Fence string `json:"fence"`
	// Env reaches every agent process in the isolation. It holds whatever
	// credentials the user put there (API keys), so the API reports names
	// only.
	Env       map[string]string `json:"-"`
	CreatedAt time.Time         `json:"created_at"`
}

type Agent struct {
	// ID is the key psps gave it: its workspace, its log and every row
	// about it are named after it.
	ID string `json:"id"`
	// Handle is the ID the operator gave it, if any: unique among all
	// agents, archived ones included, as theirs or as their key.
	Handle string      `json:"handle,omitempty"`
	Name   string      `json:"name"`
	Kind   driver.Kind `json:"kind"`
	// IsolationID is the ID of the isolation it runs in.
	IsolationID string         `json:"isolation_id"`
	Workdir     string         `json:"workdir"`
	Repo        string         `json:"repo,omitempty"`
	Options     driver.Options `json:"options"`
	SessionID   string         `json:"session_id,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	ArchivedAt  *time.Time     `json:"archived_at,omitempty"`
	// Parked: idle, and the operator has said it needs no look until it
	// does something again.
	Parked bool `json:"parked,omitempty"`
	// Line is the key of the first agent of the ones that took over from
	// one another with /new, this one included: its own key for an agent
	// that took over from none. It never changes, whatever they are
	// called.
	Line string `json:"line"`
	// Was is the ID it went by until a new session of it took that ID.
	Was string `json:"was,omitempty"`
	// ForkedFrom is the key of the agent it was forked from, and ForkOf
	// that agent's session then, which its own session starts as a copy
	// of.
	ForkedFrom string `json:"forked_from,omitempty"`
	ForkOf     string `json:"fork_of,omitempty"`
	// MadeBy is the line of the team lead that made it, if one did: its
	// turns' ends go to that lead. TurnMinutes is how long a turn of its may
	// run before psps stops it, 0 for as long as it likes.
	MadeBy      string `json:"made_by,omitempty"`
	TurnMinutes int    `json:"turn_minutes,omitempty"`
	// MadeVia is the agent that made it through the control service, if
	// one did.
	MadeVia string `json:"made_via,omitempty"`
	// SideOf is the key of the agent it is a side agent of, if it is one:
	// forked by /btw to answer a question on the side, it is shown only in
	// that agent's drawer, and is deleted, never kept archived.
	SideOf string `json:"side_of,omitempty"`
	// LastSrc is the newest shim log Seq whose events are committed.
	LastSrc int64 `json:"-"`
	// LastMessageAt is when the last message to or from it was, if any
	// was: the sidebar says how long ago.
	LastMessageAt *time.Time `json:"last_message_at,omitempty"`
}

type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS isolations (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE,
	container  TEXT NOT NULL,
	image      TEXT NOT NULL,
	cpus       INTEGER NOT NULL DEFAULT 0,
	memory     TEXT NOT NULL DEFAULT '',
	env        TEXT NOT NULL DEFAULT '{}',
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS agents (
	id          TEXT PRIMARY KEY,
	handle      TEXT,
	mail_token  TEXT,
	name        TEXT NOT NULL,
	kind        TEXT NOT NULL,
	isolation   TEXT NOT NULL REFERENCES isolations(id),
	workdir     TEXT NOT NULL,
	repo        TEXT NOT NULL DEFAULT '',
	options     TEXT NOT NULL DEFAULT '{}',
	session_id  TEXT NOT NULL DEFAULT '',
	last_src    INTEGER NOT NULL DEFAULT 0,
	created_at  TEXT NOT NULL,
	archived_at TEXT,
	parked      INTEGER NOT NULL DEFAULT 0,
	line        TEXT,
	was_handle  TEXT NOT NULL DEFAULT '',
	forked_from TEXT NOT NULL DEFAULT '',
	fork_of     TEXT NOT NULL DEFAULT '',
	made_by     TEXT NOT NULL DEFAULT '',
	turn_minutes INTEGER NOT NULL DEFAULT 0,
	made_via    TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS outbox (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	agent      TEXT NOT NULL REFERENCES agents(id),
	text       TEXT NOT NULL,
	after      INTEGER NOT NULL,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
	agent TEXT NOT NULL REFERENCES agents(id),
	id    INTEGER NOT NULL,
	src   INTEGER NOT NULL,
	body  TEXT NOT NULL,
	PRIMARY KEY (agent, id)
);
`

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// One writer is all SQLite allows anyway; a single connection turns
	// contention into queueing instead of SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + envSchema + accountSchema + mailSchema + cronSchema + todoSchema + bookmarkSchema + orderSchema + teamSchema + leadSchema + reviewSchema + jobSchema + iconSchema + guardSchema + watchSchema + teamWaitSchema + modelSchema + snapshotSchema + askSchema + routeSchema + kanbanSchema + attachmentSchema + customSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate: %w", err)
	}
	// Isolation environments can hold credentials: the store is the
	// owner's alone, whatever umask created it.
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(f, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			db.Close()
			return nil, fmt.Errorf("store: %w", err)
		}
	}
	return &Store{db: db}, nil
}

// Vacuum rewrites the database, so what was deleted from it is gone from
// the file too, not left in free pages; the checkpoint carries the rewrite
// from the write-ahead log into the file itself.
func (s *Store) Vacuum() error {
	if _, err := s.db.Exec(`VACUUM`); err != nil {
		return err
	}
	_, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// columns added after a table first shipped, with their definitions.
var added = []struct{ table, column, def string }{
	{"team_eval_runs", "job", "TEXT NOT NULL DEFAULT ''"},
	{"isolations", "network", "TEXT NOT NULL DEFAULT ''"},
	{"isolations", "fence", "TEXT NOT NULL DEFAULT 'on'"},
	{"agents", "handle", "TEXT"},
	{"agents", "mail_token", "TEXT"},
	{"mail", "delivered_at", "TEXT"},
	{"mail", "discarded_at", "TEXT"},
	{"outbox", "rewind", "INTEGER NOT NULL DEFAULT 0"},
	{"agents", "parked", "INTEGER NOT NULL DEFAULT 0"},
	{"agents", "line", "TEXT"},
	{"agents", "was_handle", "TEXT NOT NULL DEFAULT ''"},
	{"agents", "forked_from", "TEXT NOT NULL DEFAULT ''"},
	{"agents", "fork_of", "TEXT NOT NULL DEFAULT ''"},
	{"team_leads", "best_from", "INTEGER NOT NULL DEFAULT 0"},
	{"todos", "auto", "INTEGER NOT NULL DEFAULT 0"},
	{"crons", "self", "INTEGER NOT NULL DEFAULT 0"},
	{"crons", "once", "INTEGER NOT NULL DEFAULT 0"},
	{"agents", "made_by", "TEXT NOT NULL DEFAULT ''"},
	{"agents", "turn_minutes", "INTEGER NOT NULL DEFAULT 0"},
	{"team_evals", "private", "INTEGER NOT NULL DEFAULT 0"},
	{"agents", "made_via", "TEXT NOT NULL DEFAULT ''"},
	{"crons", "set_by", "TEXT NOT NULL DEFAULT ''"},
	{"team_evals", "not_run", "INTEGER NOT NULL DEFAULT 0"},
	{"isolations", "swap", "TEXT NOT NULL DEFAULT ''"},
	{"crons", "compact", "INTEGER NOT NULL DEFAULT 0"},
	{"crons", "compacted_at", "TEXT"},
	{"team_leads", "compact", "TEXT NOT NULL DEFAULT ''"},
	{"agents", "last_message_at", "TEXT"},
	{"agents", "side_of", "TEXT NOT NULL DEFAULT ''"},
	{"asks", "turn", "TEXT NOT NULL DEFAULT 'operator'"},
	{"asks", "transfer", "TEXT NOT NULL DEFAULT ''"},
	{"jobs", "elapsed_s", "INTEGER NOT NULL DEFAULT 0"},
	{"team_eval_runs", "elapsed_s", "INTEGER NOT NULL DEFAULT 0"},
	{"kanban_cards", "num", "INTEGER NOT NULL DEFAULT 0"},
	{"outbox", "images", "TEXT NOT NULL DEFAULT ''"},
	{"todos", "self", "INTEGER NOT NULL DEFAULT 0"},
	{"isolations", "disk", "TEXT NOT NULL DEFAULT ''"},
}

func hasColumn(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, table, column string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		rows.Scan(&name)
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func migrate(db *sql.DB) error {
	hadNotRun, err := hasColumn(db, "team_evals", "not_run")
	if err != nil {
		return err
	}
	hadLastMessage, err := hasColumn(db, "agents", "last_message_at")
	if err != nil {
		return err
	}
	for _, a := range added {
		have, err := hasColumn(db, a.table, a.column)
		if err != nil {
			return err
		}
		if !have {
			if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, a.table, a.column, a.def)); err != nil {
				return err
			}
		}
	}
	// An eval from before not_run that psps could not run printed nothing:
	// its output is psps's refusal alone, from its start.
	if !hadNotRun {
		if _, err := db.Exec(`UPDATE team_evals SET not_run = 1 WHERE score IS NULL AND (output LIKE 'isolation % cannot run the eval: %' OR output LIKE 'isolation % has no verified network fence: %')`); err != nil {
			return err
		}
	}
	// Agents from before last_message_at have it from their conversations,
	// as do those from before it left /compact out (IsMessage).
	var skipsCompact int
	if err := db.QueryRow(`SELECT COUNT(*) FROM meta WHERE key = ?`, lastMessageSkipsCompact).Scan(&skipsCompact); err != nil {
		return err
	}
	if !hadLastMessage || skipsCompact == 0 {
		if _, err := db.Exec(`UPDATE agents SET last_message_at = (SELECT json_extract(body, '$.time') FROM events
			WHERE agent = agents.id AND json_extract(body, '$.kind') IN ('user', 'assistant')
			AND NOT (json_extract(body, '$.kind') = 'user' AND trim(COALESCE(json_extract(body, '$.text'), '')) = ?)
			ORDER BY id DESC LIMIT 1)`, CompactCommand); err != nil {
			return err
		}
		if _, err := db.Exec(`INSERT INTO meta (key, value) VALUES (?, '1') ON CONFLICT(key) DO NOTHING`, lastMessageSkipsCompact); err != nil {
			return err
		}
	}
	// NULL is no handle, or no mail token yet; any number of agents have
	// none.
	for _, q := range []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS agents_handle ON agents(handle)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS agents_mail_token ON agents(mail_token)`,
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	if err := migrateIsolationIDs(db); err != nil {
		return err
	}
	if err := seedCustomSources(db); err != nil {
		return err
	}
	return migrateKanbanKeys(db)
}

// migrateIsolationIDs gives isolations from before IDs one: the name their
// container, network and volumes are named after, which is their name
// unless they were renamed (a base column remembered it then). The column
// that was the name becomes the ID, so every row pointing at an isolation,
// foreign keys included, keeps pointing at it; the name is a column of its
// own from then on.
func migrateIsolationIDs(db *sql.DB) error {
	if have, err := hasColumn(db, "isolations", "id"); err != nil || have {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`PRAGMA defer_foreign_keys = ON`); err != nil {
		return err
	}
	hasBase, err := hasColumn(tx, "isolations", "base")
	if err != nil {
		return err
	}
	moves := map[string]string{} // name -> base, for renamed isolations
	if hasBase {
		rows, err := tx.Query(`SELECT name, base FROM isolations WHERE base != '' AND base != name`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var name, base string
			rows.Scan(&name, &base)
			moves[name] = base
		}
		rows.Close()
	}
	for _, q := range []string{
		`ALTER TABLE isolations RENAME COLUMN name TO id`,
		`ALTER TABLE isolations ADD COLUMN name TEXT NOT NULL DEFAULT ''`,
		`UPDATE isolations SET name = id`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	// A renamed isolation's ID is its base. Moved in two steps, through a
	// value no name can be: a base can be another isolation's name, and so
	// for now its ID.
	move := func(from, to string) error {
		if _, err := tx.Exec(`UPDATE isolations SET id = ? WHERE id = ?`, to, from); err != nil {
			return err
		}
		for _, table := range []string{"agents", "exposures", "tokens", "account_links"} {
			if _, err := tx.Exec(`UPDATE `+table+` SET isolation = ? WHERE isolation = ?`, to, from); err != nil {
				return err
			}
		}
		return nil
	}
	for name := range moves {
		if err := move(name, "#"+name); err != nil {
			return err
		}
	}
	for name, base := range moves {
		if err := move("#"+name, base); err != nil {
			return err
		}
	}
	if hasBase {
		if _, err := tx.Exec(`ALTER TABLE isolations DROP COLUMN base`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX isolations_name ON isolations(name)`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTS(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// ErrExists refuses a name another isolation has, or an ID another agent
// has.
var ErrExists = errors.New("already exists")

func (s *Store) PutIsolation(iso Isolation) error {
	if iso.ID == "" || iso.Name == "" {
		return errors.New("store: an isolation needs an ID and a name")
	}
	env, _ := json.Marshal(iso.Env)
	if iso.Fence == "" {
		iso.Fence = "on"
	}
	_, err := s.db.Exec(`INSERT INTO isolations (id, name, container, image, cpus, memory, env, created_at, network, fence, swap, disk)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, container=excluded.container, image=excluded.image,
			cpus=excluded.cpus, memory=excluded.memory, env=excluded.env,
			network=excluded.network, fence=excluded.fence, swap=excluded.swap, disk=excluded.disk`,
		iso.ID, iso.Name, iso.Container, iso.Image, iso.CPUs, iso.Memory, string(env), ts(iso.CreatedAt), iso.Network, iso.Fence, iso.Swap, iso.Disk)
	return err
}

func scanIsolation(row interface{ Scan(...any) error }) (Isolation, error) {
	var iso Isolation
	var env, created string
	err := row.Scan(&iso.ID, &iso.Name, &iso.Container, &iso.Image, &iso.CPUs, &iso.Memory, &env, &created, &iso.Network, &iso.Fence, &iso.Swap, &iso.Disk)
	if errors.Is(err, sql.ErrNoRows) {
		return iso, ErrNotFound
	}
	json.Unmarshal([]byte(env), &iso.Env)
	iso.CreatedAt = parseTS(created)
	return iso, err
}

const isolationCols = `id, name, container, image, cpus, memory, env, created_at, network, fence, swap, disk`

// Isolation is the isolation with that ID.
func (s *Store) Isolation(id string) (Isolation, error) {
	return scanIsolation(s.db.QueryRow(`SELECT `+isolationCols+` FROM isolations WHERE id = ?`, id))
}

// IsolationNamed is the isolation people call name: never the host's row.
func (s *Store) IsolationNamed(name string) (Isolation, error) {
	return scanIsolation(s.db.QueryRow(`SELECT `+isolationCols+` FROM isolations WHERE name = ? AND id != ?`, name, HostIsolation))
}

func (s *Store) Isolations() ([]Isolation, error) {
	rows, err := s.db.Query(`SELECT `+isolationCols+` FROM isolations WHERE id != ? ORDER BY name`, HostIsolation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Isolation
	for rows.Next() {
		iso, err := scanIsolation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, iso)
	}
	return out, rows.Err()
}

func (s *Store) DeleteIsolation(id string) error {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM agents WHERE isolation = ?`, id).Scan(&n)
	if n > 0 {
		return fmt.Errorf("%d agent(s) still belong to it", n)
	}
	if _, err := s.db.Exec(`DELETE FROM cli_models WHERE isolation = ?`, id); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM transfer_routes WHERE from_iso = ? OR to_iso = ?`, id, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM isolations WHERE id = ?`, id)
	return err
}

// RenameIsolation gives an isolation a new name. Nothing else names it by
// name, so nothing else changes.
func (s *Store) RenameIsolation(id, to string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM isolations WHERE name = ? AND id != ?`, to, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("isolation %s %w", to, ErrExists)
	}
	res, err := tx.Exec(`UPDATE isolations SET name = ? WHERE id = ?`, to, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("isolation %s: %w", id, ErrNotFound)
	}
	return tx.Commit()
}

// CreateAgent stores a new agent; neither its key nor its handle may be
// any agent's key or handle.
func (s *Store) CreateAgent(a Agent) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ref := range []string{a.ID, a.Handle} {
		if err := refFree(tx, ref, ""); err != nil {
			return err
		}
	}
	if err := insertAgent(tx, a); err != nil {
		return err
	}
	return tx.Commit()
}

func insertAgent(tx *sql.Tx, a Agent) error {
	opts, _ := json.Marshal(a.Options)
	_, err := tx.Exec(`INSERT INTO agents (id, handle, name, kind, isolation, workdir, repo, options, session_id, created_at, line, forked_from, fork_of, made_by, turn_minutes, made_via, side_of)
		VALUES (?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Handle, a.Name, string(a.Kind), a.IsolationID, a.Workdir, a.Repo, string(opts), a.SessionID, ts(a.CreatedAt), a.Line, a.ForkedFrom, a.ForkOf,
		a.MadeBy, a.TurnMinutes, a.MadeVia, a.SideOf)
	return err
}

// Renew archives the live agent old and stores next in its place, at once:
// next takes old's ID, its crons and todos and the mail waiting for it, and goes on
// its line; old keeps its history, and the ID it went by as Was.
func (s *Store) Renew(old string, next Agent, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var line, handle string
	err = tx.QueryRow(`SELECT COALESCE(line, id), COALESCE(handle, '') FROM agents WHERE id = ? AND archived_at IS NULL`, old).Scan(&line, &handle)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("live agent %s: %w", old, ErrNotFound)
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE agents SET archived_at = ?, handle = NULL, was_handle = ?, parked = 0 WHERE id = ?`, ts(at), handle, old); err != nil {
		return err
	}
	if err := refFree(tx, next.ID, ""); err != nil {
		return err
	}
	next.Handle, next.Line = handle, line
	if err := insertAgent(tx, next); err != nil {
		return err
	}
	for _, q := range []string{`UPDATE crons SET agent = ? WHERE agent = ?`, `UPDATE todos SET agent = ? WHERE agent = ?`, `UPDATE mail SET agent = ? WHERE agent = ? AND ` + waiting} {
		if _, err := tx.Exec(q, next.ID, old); err != nil {
			return err
		}
	}
	if err := handOverWatches(tx, next.ID, old); err != nil {
		return err
	}
	return tx.Commit()
}

// Restore brings the archived agent id back as its line's live session, at
// once. The line's ID goes with it: a live session on the line is archived
// in its place, as /new would, and hands over its ID, its crons and todos and
// the mail waiting for it; with none live, the session that went by the ID last
// hands it over. An agent that gets no ID that way keeps its own, or else
// goes by fallback. replaced is the live session archived, if any.
func (s *Store) Restore(id, fallback string, at time.Time) (replaced string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var line, own string
	var archived sql.NullString
	err = tx.QueryRow(`SELECT COALESCE(line, id), COALESCE(handle, ''), archived_at FROM agents WHERE id = ?`, id).Scan(&line, &own, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("agent %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	if !archived.Valid {
		return "", fmt.Errorf("agent %s is not archived: %w", id, ErrExists)
	}
	// The line's ID: its live session's, or else the latest one's to go by it.
	var holder, handle string
	err = tx.QueryRow(`SELECT id, COALESCE(handle, '') FROM agents WHERE COALESCE(line, id) = ? AND archived_at IS NULL`, line).Scan(&holder, &handle)
	switch {
	case err == nil:
		replaced = holder
		if _, err := tx.Exec(`UPDATE agents SET archived_at = ?, handle = NULL, was_handle = ?, parked = 0 WHERE id = ?`, ts(at), handle, holder); err != nil {
			return "", err
		}
		for _, q := range []string{`UPDATE crons SET agent = ? WHERE agent = ?`, `UPDATE todos SET agent = ? WHERE agent = ?`, `UPDATE mail SET agent = ? WHERE agent = ? AND ` + waiting} {
			if _, err := tx.Exec(q, id, holder); err != nil {
				return "", err
			}
		}
		if err := handOverWatches(tx, id, holder); err != nil {
			return "", err
		}
	case errors.Is(err, sql.ErrNoRows):
		if own != "" {
			break
		}
		err = tx.QueryRow(`SELECT id, handle FROM agents WHERE COALESCE(line, id) = ? AND id != ? AND handle IS NOT NULL
			ORDER BY created_at DESC LIMIT 1`, line, id).Scan(&holder, &handle)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(`UPDATE agents SET handle = NULL, was_handle = ? WHERE id = ?`, handle, holder); err != nil {
			return "", err
		}
	default:
		return "", err
	}
	if handle == "" {
		handle = own
	}
	if handle == "" {
		handle = fallback
	}
	if err := refFree(tx, handle, id); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE agents SET archived_at = NULL, handle = NULLIF(?, ''), was_handle = CASE WHEN ? = '' THEN was_handle ELSE '' END WHERE id = ?`,
		handle, handle, id); err != nil {
		return "", err
	}
	return replaced, tx.Commit()
}

// refFree refuses ref if an agent other than except has it as its key or
// its handle. "" is no ref.
func refFree(q interface {
	QueryRow(string, ...any) *sql.Row
}, ref, except string) error {
	if ref == "" {
		return nil
	}
	var other string
	err := q.QueryRow(`SELECT id FROM agents WHERE (id = ? OR handle = ?) AND id != ?`, ref, ref, except).Scan(&other)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	return fmt.Errorf("agent ID %s %w (agent %s)", ref, ErrExists, other)
}

// RefFree refuses ref, with ErrExists, if an agent has it as its key or its
// handle.
func (s *Store) RefFree(ref string) error { return refFree(s.db, ref, "") }

// KeyFree refuses a new agent's key that RefFree would, or that names a
// line, a deleted agent's included.
func (s *Store) KeyFree(key string) error {
	if err := refFree(s.db, key, ""); err != nil {
		return err
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM agents WHERE line = ?`, key).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("agent key %s names a line: %w", key, ErrExists)
	}
	return nil
}

// AgentByHandle is the agent the operator gave the ID handle.
func (s *Store) AgentByHandle(handle string) (Agent, error) {
	return scanAgent(s.db.QueryRow(`SELECT `+agentCols+` FROM agents WHERE handle = ?`, handle))
}

const agentCols = `id, COALESCE(handle, ''), name, kind, isolation, workdir, repo, options, session_id, last_src, created_at, archived_at, parked, COALESCE(line, id), was_handle, forked_from, fork_of, made_by, turn_minutes, made_via, last_message_at, side_of`

func scanAgent(row interface{ Scan(...any) error }) (Agent, error) {
	var a Agent
	var kind, opts, created string
	var archived, lastMessage sql.NullString
	err := row.Scan(&a.ID, &a.Handle, &a.Name, &kind, &a.IsolationID, &a.Workdir, &a.Repo, &opts, &a.SessionID,
		&a.LastSrc, &created, &archived, &a.Parked, &a.Line, &a.Was, &a.ForkedFrom, &a.ForkOf, &a.MadeBy, &a.TurnMinutes, &a.MadeVia, &lastMessage, &a.SideOf)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	a.Kind = driver.Kind(kind)
	json.Unmarshal([]byte(opts), &a.Options)
	a.CreatedAt = parseTS(created)
	if archived.Valid {
		t := parseTS(archived.String)
		a.ArchivedAt = &t
	}
	if lastMessage.Valid {
		if t := parseTS(lastMessage.String); !t.IsZero() {
			a.LastMessageAt = &t
		}
	}
	return a, err
}

func (s *Store) Agent(id string) (Agent, error) {
	return scanAgent(s.db.QueryRow(`SELECT `+agentCols+` FROM agents WHERE id = ?`, id))
}

func (s *Store) Agents() ([]Agent, error) {
	rows, err := s.db.Query(`SELECT ` + agentCols + ` FROM agents ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteAgent removes an agent and everything stored for it, the mail it
// was sent included (from its senders' histories too: it was its). Mail it
// wrote stays, in its recipients' histories. A line no agent is on any more
// goes from the sidebar's lists and its team, and leads none.
func (s *Store) DeleteAgent(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var line string
	if err := tx.QueryRow(`SELECT COALESCE(line, id) FROM agents WHERE id = ?`, id).Scan(&line); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, q := range []string{`DELETE FROM events WHERE agent = ?`, `DELETE FROM outbox WHERE agent = ?`, `DELETE FROM mail WHERE agent = ?`, `DELETE FROM crons WHERE agent = ?`, `DELETE FROM todos WHERE agent = ?`, `DELETE FROM ask_notes WHERE ask IN (SELECT id FROM asks WHERE agent = ?)`, `DELETE FROM asks WHERE agent = ?`,
		`DELETE FROM spent WHERE agent = ?`, `DELETE FROM receipts WHERE agent = ?`, `DELETE FROM team_waits WHERE agent = ?`, `DELETE FROM snapshots WHERE agent = ?`, `DELETE FROM attachments WHERE agent = ?`, `DELETE FROM watches WHERE sender = ?1 OR target = ?1`, `DELETE FROM agents WHERE id = ?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if line != "" {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM agents WHERE COALESCE(line, id) = ?`, line).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			for _, q := range []string{`DELETE FROM agent_order WHERE line = ?`, `DELETE FROM team_lines WHERE line = ?`, `DELETE FROM team_leads WHERE line = ?`, `DELETE FROM line_icons WHERE line = ?`, `DELETE FROM line_guards WHERE line = ?`} {
				if _, err := tx.Exec(q, line); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

// SetParked parks an agent or takes it out of being parked.
func (s *Store) SetParked(id string, parked bool) error {
	_, err := s.db.Exec(`UPDATE agents SET parked = ? WHERE id = ?`, parked, id)
	return err
}

func (s *Store) SetOptions(id string, o driver.Options) error {
	b, _ := json.Marshal(o)
	_, err := s.db.Exec(`UPDATE agents SET options = ? WHERE id = ?`, string(b), id)
	return err
}

// SetMadeVia says the agent that made agent id through the control
// service.
func (s *Store) SetMadeVia(id, via string) error {
	_, err := s.db.Exec(`UPDATE agents SET made_via = ? WHERE id = ?`, via, id)
	return err
}

// CutLoose takes every session of line from the agent that made it, a
// team's lead or one through the control service: made by no one, and
// with no turn limit, which only a lead's agents have.
func (s *Store) CutLoose(line string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM team_waits WHERE agent IN (SELECT id FROM agents WHERE COALESCE(line, id) = ? AND made_by != '')`, line); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE agents SET turn_minutes = CASE WHEN made_by != '' THEN 0 ELSE turn_minutes END, made_by = '', made_via = ''
		WHERE COALESCE(line, id) = ?`, line); err != nil {
		return err
	}
	return tx.Commit()
}

// RenameAgent changes what is set of an agent's name and handle at once:
// both, or neither if its handle is taken. A handle of "" takes it away.
func (s *Store) RenameAgent(id string, name, handle *string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if handle != nil {
		if err := refFree(tx, *handle, id); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`UPDATE agents SET name = COALESCE(?, name), handle = CASE WHEN ? THEN NULLIF(?, '') ELSE handle END WHERE id = ?`,
		name, handle != nil, deref(handle), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("agent %s: %w", id, ErrNotFound)
	}
	return tx.Commit()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (s *Store) SetAgentName(id, name string) error {
	res, err := s.db.Exec(`UPDATE agents SET name = ? WHERE id = ?`, name, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("agent %s: %w", id, ErrNotFound)
	}
	return nil
}

func (s *Store) SetSessionID(id, sessionID string) error {
	_, err := s.db.Exec(`UPDATE agents SET session_id = ? WHERE id = ?`, sessionID, id)
	return err
}

// SetSideOf makes the agent id a side agent of of, or, of "", one of its own.
func (s *Store) SetSideOf(id, of string) error {
	_, err := s.db.Exec(`UPDATE agents SET side_of = ? WHERE id = ?`, of, id)
	return err
}

func (s *Store) SetArchived(id string, at *time.Time) error {
	var v any
	if at != nil {
		v = ts(*at)
	}
	_, err := s.db.Exec(`UPDATE agents SET archived_at = ? WHERE id = ?`, v, id)
	return err
}

// Commit stores the events derived from shim record src and advances the
// agent's read position, atomically: after a crash the daemon re-derives
// exactly the events that were not committed. It returns evs with IDs.
func (s *Store) Commit(agentID string, src int64, evs []event.Event) ([]event.Event, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var last int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM events WHERE agent = ?`, agentID).Scan(&last); err != nil {
		return nil, err
	}
	out := make([]event.Event, 0, len(evs))
	var message time.Time
	for _, e := range evs {
		if e.Ephemeral {
			continue
		}
		last++
		e.ID = last
		b, _ := json.Marshal(e)
		if _, err := tx.Exec(`INSERT INTO events (agent, id, src, body) VALUES (?, ?, ?, ?)`, agentID, e.ID, e.Src, string(b)); err != nil {
			return nil, err
		}
		if IsMessage(e) && !e.Time.IsZero() {
			message = e.Time
		}
		out = append(out, e)
	}
	if !message.IsZero() {
		if _, err := tx.Exec(`UPDATE agents SET last_message_at = ? WHERE id = ?`, ts(message), agentID); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE agents SET last_src = ? WHERE id = ? AND last_src < ?`, src, agentID, src); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// IsMessage: e is a message to or from the agent, what its last message
// time counts. /compact is none: it tidies the conversation, says nothing
// in it.
func IsMessage(e event.Event) bool {
	if e.Kind == event.KindUser && strings.TrimSpace(e.Text) == CompactCommand {
		return false
	}
	return !e.Ephemeral && (e.Kind == event.KindUser || e.Kind == event.KindAssistant)
}

// lastMessageSkipsCompact is the meta key that says last_message_at was
// worked out again once IsMessage left /compact out.
const lastMessageSkipsCompact = "last_message_skips_compact"

// CopyEvents puts the conversation of agent from in front of agent to's,
// which has none yet: a fork's history, as its session starts as a copy.
// Their Src is the shim log record of from's, not to's, so each is moved
// below zero, in order, with the ranges of from's rewinds: none can then be
// taken for a record of to's, so nothing of to's is folded by a rewind of
// from's and no copied message can be gone back to (to's CLI never had
// it). An approval still open in from is closed void in to, which cannot
// answer it, and note, if any, ends the copy.
func (s *Store) CopyEvents(from, to, note string) error {
	evs, err := s.Events(from, 0, 0)
	if err != nil {
		return err
	}
	var top int64
	for _, e := range evs {
		top = max(top, e.Src)
	}
	shift := func(src int64) int64 { return src - top - 1 }
	open := map[string]bool{}
	var out []event.Event
	for _, e := range evs {
		e.ID, e.Agent, e.Src = 0, to, shift(e.Src)
		if e.Rewind != nil {
			r := *e.Rewind
			r.From, r.To = shift(r.From), shift(r.To)
			e.Rewind = &r
		}
		if e.Approval != nil {
			switch e.Kind {
			case event.KindApproval:
				open[e.Approval.ID] = true
			case event.KindApprovalDone:
				delete(open, e.Approval.ID)
			}
		}
		out = append(out, e)
	}
	now := time.Now().UTC()
	for _, e := range evs {
		if e.Kind == event.KindApproval && e.Approval != nil && open[e.Approval.ID] {
			delete(open, e.Approval.ID)
			out = append(out, event.Event{Agent: to, Src: -1, Time: now, Kind: event.KindApprovalDone,
				Approval: &event.Approval{ID: e.Approval.ID, Kind: e.Approval.Kind, Decision: "void"}})
		}
	}
	if note != "" {
		out = append(out, event.Event{Agent: to, Src: -1, Time: now, Kind: event.KindNotice, Text: note})
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM events WHERE agent = ?`, to).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("agent %s already has a conversation", to)
	}
	for i, e := range out {
		e.ID = int64(i + 1)
		b, _ := json.Marshal(e)
		if _, err := tx.Exec(`INSERT INTO events (agent, id, src, body) VALUES (?, ?, ?, ?)`, to, e.ID, e.Src, string(b)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Event returns one stored event.
func (s *Store) Event(agentID string, id int64) (event.Event, error) {
	var body string
	err := s.db.QueryRow(`SELECT body FROM events WHERE agent = ? AND id = ?`, agentID, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return event.Event{}, fmt.Errorf("event %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return event.Event{}, err
	}
	var e event.Event
	return e, json.Unmarshal([]byte(body), &e)
}

// LastUserText is the text of the last message that reached agentID, its
// last request; ok is false when none has.
func (s *Store) LastUserText(agentID string) (text string, ok bool, err error) {
	return lastUserText(s.db, agentID)
}

func lastUserText(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, agentID string) (text string, ok bool, err error) {
	err = q.QueryRow(`SELECT COALESCE(json_extract(body, '$.text'), '') FROM events
		WHERE agent = ? AND json_extract(body, '$.kind') = ? ORDER BY id DESC LIMIT 1`, agentID, event.KindUser).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return text, err == nil, err
}

// Events returns stored events with ID > after, oldest first.
func (s *Store) Events(agentID string, after int64, limit int) ([]event.Event, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	rows, err := s.db.Query(`SELECT body FROM events WHERE agent = ? AND id > ? ORDER BY id LIMIT ?`, agentID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []event.Event
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var e event.Event
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EventsTail is the end of an agent's history before event before (0: the
// whole of it): its last limit events at least, back to the user message
// the first of them follows, so no answer comes without what it answers.
// Earlier is whether there are events before those.
func (s *Store) EventsTail(agentID string, before int64, limit int) (evs []event.Event, earlier bool, err error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	if limit <= 0 {
		limit = 1
	}
	// start is the first event sent; 0 sends from the beginning.
	var start int64
	err = s.db.QueryRow(`SELECT id FROM events WHERE agent = ? AND id < ? ORDER BY id DESC LIMIT 1 OFFSET ?`, agentID, before, limit-1).Scan(&start)
	if errors.Is(err, sql.ErrNoRows) {
		start, err = 0, nil
	}
	if err != nil {
		return nil, false, err
	}
	if start > 0 {
		var turn sql.NullInt64
		if err := s.db.QueryRow(`SELECT MAX(id) FROM events WHERE agent = ? AND id <= ? AND json_extract(body, '$.kind') = 'user'`, agentID, start).Scan(&turn); err != nil {
			return nil, false, err
		}
		start = turn.Int64
	}
	if start > 0 {
		if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM events WHERE agent = ? AND id < ?)`, agentID, start).Scan(&earlier); err != nil {
			return nil, false, err
		}
	}
	evs, err = s.eventsFrom(agentID, start, before)
	return evs, earlier, err
}

// eventsFrom is an agent's events from start up to before.
func (s *Store) eventsFrom(agentID string, start, before int64) (evs []event.Event, err error) {
	rows, err := s.db.Query(`SELECT body FROM events WHERE agent = ? AND id >= ? AND id < ? ORDER BY id`, agentID, start, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var e event.Event
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			return nil, err
		}
		evs = append(evs, e)
	}
	return evs, rows.Err()
}

// windowReach is how many times its limit a window may be, to begin at a
// user message.
const windowReach = 3

// EventsWindow is EventsTail, but no turn makes it long: one of thousands
// of events is not read whole for its last. Where the user message is
// further back than windowReach times limit, the window is the last limit
// events, or from the first approval in the turn not decided yet, which
// must not go unseen, and asked is that message's text.
func (s *Store) EventsWindow(agentID string, before int64, limit int) (evs []event.Event, earlier bool, asked string, err error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	limit = max(limit, 1)
	// nth is the ID of the nth event from the window's end, 0 if there are fewer.
	nth := func(n int) (id int64, err error) {
		err = s.db.QueryRow(`SELECT id FROM events WHERE agent = ? AND id < ? ORDER BY id DESC LIMIT 1 OFFSET ?`, agentID, before, n-1).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return id, err
	}
	start, err := nth(limit)
	if err != nil {
		return nil, false, "", err
	}
	if start > 0 {
		var turn int64
		err := s.db.QueryRow(`SELECT id, COALESCE(json_extract(body, '$.text'), '') FROM events
			WHERE agent = ? AND id <= ? AND json_extract(body, '$.kind') = 'user' ORDER BY id DESC LIMIT 1`, agentID, start).Scan(&turn, &asked)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, false, "", err
		}
		reach, err := nth(limit * windowReach)
		if err != nil {
			return nil, false, "", err
		}
		if turn >= reach {
			start, asked = turn, ""
		} else {
			var open sql.NullInt64
			if err := s.db.QueryRow(`SELECT MIN(e.id) FROM events e WHERE e.agent = ? AND e.id >= ? AND e.id < ? AND json_extract(e.body, '$.kind') = 'approval'
				AND NOT EXISTS (SELECT 1 FROM events d WHERE d.agent = e.agent AND d.id > e.id AND json_extract(d.body, '$.kind') = 'approval_done'
					AND json_extract(d.body, '$.approval.id') = json_extract(e.body, '$.approval.id'))`, agentID, turn, start).Scan(&open); err != nil {
				return nil, false, "", err
			}
			if open.Valid {
				start = open.Int64
			}
		}
	}
	if start > 0 {
		if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM events WHERE agent = ? AND id < ?)`, agentID, start).Scan(&earlier); err != nil {
			return nil, false, "", err
		}
	}
	evs, err = s.eventsFrom(agentID, start, before)
	return evs, earlier, asked, err
}

// Pending is a user message the daemon accepted and the agent's log does not
// show yet. After is the newest log Seq known when it was accepted; only a
// later delivery can be this one. Rewind, when set, is the log Seq of the
// user message it replaces: the agent goes back to before that one first.
type Pending struct {
	ID     int64
	Text   string
	After  int64
	Rewind int64
	// Images go with Text: each the path the agent's CLI reads it at.
	Images []string
}

// AddPending records a message before anything tries to deliver it, so a
// daemon that dies in between still delivers it after restart.
func (s *Store) AddPending(agentID, text string, after int64) (int64, error) {
	return s.AddRewind(agentID, text, after, 0)
}

// AddRewind records a message that replaces the one at log Seq rewind.
func (s *Store) AddRewind(agentID, text string, after, rewind int64) (int64, error) {
	return s.AddMessage(agentID, Pending{Text: text, After: after, Rewind: rewind}, nil)
}

// AddMessage records p (its ID aside) for agentID, and, in the same
// transaction, that the agent holds the attachments names, the images p
// carries by the names they are kept under.
func (s *Store) AddMessage(agentID string, p Pending, names []string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	images := ""
	if len(p.Images) > 0 {
		b, _ := json.Marshal(p.Images)
		images = string(b)
	}
	res, err := tx.Exec(`INSERT INTO outbox (agent, text, after, rewind, images, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		agentID, p.Text, p.After, p.Rewind, images, ts(time.Now()))
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := holdAttachments(tx, agentID, names); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (s *Store) Pending(agentID string) ([]Pending, error) {
	rows, err := s.db.Query(`SELECT id, text, after, rewind, images FROM outbox WHERE agent = ? ORDER BY id`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Pending
	for rows.Next() {
		var p Pending
		var images string
		if err := rows.Scan(&p.ID, &p.Text, &p.After, &p.Rewind, &images); err != nil {
			return nil, err
		}
		if images != "" {
			if err := json.Unmarshal([]byte(images), &p.Images); err != nil {
				return nil, fmt.Errorf("outbox %d: images: %w", p.ID, err)
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) DeletePending(id int64) error {
	_, err := s.db.Exec(`DELETE FROM outbox WHERE id = ?`, id)
	return err
}

// Snapshot writes a consistent copy of the database at path to dst, which
// must not exist, while a daemon may be using it: SQLite's VACUUM INTO
// reads one transaction's view, the WAL's committed pages included.
func Snapshot(path, dst string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, dst); err != nil {
		return fmt.Errorf("store: snapshot: %w", err)
	}
	return os.Chmod(dst, 0o600)
}
