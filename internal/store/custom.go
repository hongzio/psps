package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Custom services (internal/proxy/customproxy): the ones the operator
// installed, and every run of their actions. A service itself is its
// folder; what is kept here is that it is installed and where it came
// from. Its envs and exposures are a service's like any other's.

const customSchema = `
CREATE TABLE IF NOT EXISTS custom_services (
	name         TEXT PRIMARY KEY,
	origin       TEXT NOT NULL,
	installed_at TEXT NOT NULL,
	updated_at   TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS custom_runs (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	service    TEXT NOT NULL,
	env        TEXT NOT NULL,
	action     TEXT NOT NULL,
	lock       TEXT NOT NULL DEFAULT '',
	isolation  TEXT NOT NULL DEFAULT '',
	agent      TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL,
	exit       INTEGER,
	error      TEXT NOT NULL DEFAULT '',
	digest     TEXT NOT NULL DEFAULT '',
	limit_s    INTEGER NOT NULL DEFAULT 0,
	started_at TEXT NOT NULL,
	ended_at   TEXT
);
CREATE INDEX IF NOT EXISTS custom_runs_status ON custom_runs(status);
CREATE TABLE IF NOT EXISTS custom_sources (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	source   TEXT NOT NULL,
	ref      TEXT NOT NULL DEFAULT '',
	git_env  TEXT NOT NULL DEFAULT '',
	added_at TEXT NOT NULL,
	UNIQUE (source, ref)
);
`

// CustomSource is a source the operator keeps, to install services from
// without typing it again: a GitHub repository (Source owner/repo[/PATH],
// at Ref, read with GitEnv's token) or a folder of the Mac's (Source its
// path).
type CustomSource struct {
	ID      int64     `json:"id"`
	Source  string    `json:"source"`
	Ref     string    `json:"ref,omitempty"`
	GitEnv  string    `json:"git_env,omitempty"`
	AddedAt time.Time `json:"added_at"`
}

// PutCustomSource keeps a source; one kept already (the same source at
// the same ref) is read with GitEnv's token from now on.
func (s *Store) PutCustomSource(c CustomSource) (CustomSource, error) {
	if c.AddedAt.IsZero() {
		c.AddedAt = time.Now().UTC()
	}
	err := s.db.QueryRow(`INSERT INTO custom_sources (source, ref, git_env, added_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(source, ref) DO UPDATE SET git_env=excluded.git_env
		RETURNING id, added_at`, c.Source, c.Ref, c.GitEnv, ts(c.AddedAt)).Scan(&c.ID, new(string))
	if err != nil {
		return c, err
	}
	return s.customSource(c.ID)
}

func (s *Store) customSource(id int64) (CustomSource, error) {
	var c CustomSource
	var added string
	err := s.db.QueryRow(`SELECT id, source, ref, git_env, added_at FROM custom_sources WHERE id = ?`, id).Scan(&c.ID, &c.Source, &c.Ref, &c.GitEnv, &added)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	c.AddedAt = parseTS(added)
	return c, err
}

// CustomSources is every source kept, the first kept first.
func (s *Store) CustomSources() ([]CustomSource, error) {
	rows, err := s.db.Query(`SELECT id, source, ref, git_env, added_at FROM custom_sources ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomSource
	for rows.Next() {
		var c CustomSource
		var added string
		if err := rows.Scan(&c.ID, &c.Source, &c.Ref, &c.GitEnv, &added); err != nil {
			return nil, err
		}
		c.AddedAt = parseTS(added)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteCustomSource forgets a source; what was installed from it stays.
func (s *Store) DeleteCustomSource(id int64) error {
	res, err := s.db.Exec(`DELETE FROM custom_sources WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// customSourcesSeeded is the meta key that says the repositories installed
// services came from were kept as sources, once, when sources began.
const customSourcesSeeded = "custom_sources_seeded"

// seedCustomSources keeps, once, each repository an installed service came
// from as a source, at the ref it follows and with the git env that reads
// it; one forgotten later is not kept again.
func seedCustomSources(db *sql.DB) error {
	var done int
	if err := db.QueryRow(`SELECT COUNT(*) FROM meta WHERE key = ?`, customSourcesSeeded).Scan(&done); err != nil || done > 0 {
		return err
	}
	if _, err := db.Exec(`INSERT INTO custom_sources (source, ref, git_env, added_at)
		SELECT json_extract(origin, '$.repo'), COALESCE(json_extract(origin, '$.ref'), ''), COALESCE(json_extract(origin, '$.git_env'), ''), MIN(installed_at)
		FROM custom_services WHERE COALESCE(json_extract(origin, '$.repo'), '') != ''
		GROUP BY 1, 2 ORDER BY MIN(installed_at)
		ON CONFLICT(source, ref) DO NOTHING`); err != nil {
		return err
	}
	_, err := db.Exec(`INSERT INTO meta (key, value) VALUES (?, '1') ON CONFLICT(key) DO NOTHING`, customSourcesSeeded)
	return err
}

// CustomService is an installed service: its name and where it came from
// (a customproxy.Origin, as JSON).
type CustomService struct {
	Name        string          `json:"name"`
	Origin      json.RawMessage `json:"origin"`
	InstalledAt time.Time       `json:"installed_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

func (s *Store) PutCustomService(c CustomService) error {
	now := time.Now().UTC()
	if c.InstalledAt.IsZero() {
		c.InstalledAt = now
	}
	_, err := s.db.Exec(`INSERT INTO custom_services (name, origin, installed_at, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET origin=excluded.origin, updated_at=excluded.updated_at`,
		c.Name, string(c.Origin), ts(c.InstalledAt), ts(now))
	return err
}

func (s *Store) CustomServices() ([]CustomService, error) {
	rows, err := s.db.Query(`SELECT name, origin, installed_at, updated_at FROM custom_services ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomService
	for rows.Next() {
		var c CustomService
		var origin, in, up string
		if err := rows.Scan(&c.Name, &origin, &in, &up); err != nil {
			return nil, err
		}
		c.Origin, c.InstalledAt, c.UpdatedAt = json.RawMessage(origin), parseTS(in), parseTS(up)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteCustomService forgets an installed service, and its envs and
// exposures with it.
func (s *Store) DeleteCustomService(name string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM custom_services WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	for _, q := range []string{`DELETE FROM exposures WHERE service = ?`, `DELETE FROM tokens WHERE service = ?`, `DELETE FROM envs WHERE service = ?`} {
		if _, err := tx.Exec(q, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Run statuses: running until its supervisor writes how it ended, or is
// found gone without having written it (lost).
const (
	RunRunning   = "running"
	RunDone      = "done"
	RunFailed    = "failed"
	RunTimeout   = "timeout"
	RunCancelled = "cancelled"
	RunLost      = "lost"
)

// CustomRun is one run of an action. Isolation and Agent are who asked,
// by ID; both empty, the operator did.
type CustomRun struct {
	ID        int64         `json:"id"`
	Service   string        `json:"service"`
	Env       string        `json:"env"`
	Action    string        `json:"action"`
	Lock      string        `json:"lock,omitempty"`
	Isolation string        `json:"isolation,omitempty"`
	Agent     string        `json:"agent,omitempty"`
	Status    string        `json:"status"`
	Exit      *int          `json:"exit,omitempty"`
	Error     string        `json:"error,omitempty"`
	Digest    string        `json:"digest,omitempty"`
	Limit     time.Duration `json:"limit"`
	StartedAt time.Time     `json:"started_at"`
	EndedAt   *time.Time    `json:"ended_at,omitempty"`
}

const runCols = `id, service, env, action, lock, isolation, agent, status, exit, error, digest, limit_s, started_at, ended_at`

func scanRun(r scanner) (CustomRun, error) {
	var c CustomRun
	var exit sql.NullInt64
	var started string
	var ended sql.NullString
	var limit int64
	if err := r.Scan(&c.ID, &c.Service, &c.Env, &c.Action, &c.Lock, &c.Isolation, &c.Agent, &c.Status, &exit, &c.Error, &c.Digest, &limit, &started, &ended); err != nil {
		return c, err
	}
	if exit.Valid {
		n := int(exit.Int64)
		c.Exit = &n
	}
	c.Limit, c.StartedAt = time.Duration(limit)*time.Second, parseTS(started)
	if ended.Valid {
		t := parseTS(ended.String)
		c.EndedAt = &t
	}
	return c, nil
}

// AddCustomRun keeps a run that is starting, and gives it its number.
func (s *Store) AddCustomRun(c CustomRun) (CustomRun, error) {
	if c.StartedAt.IsZero() {
		c.StartedAt = time.Now().UTC()
	}
	c.Status = RunRunning
	res, err := s.db.Exec(`INSERT INTO custom_runs (service, env, action, lock, isolation, agent, status, digest, limit_s, started_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Service, c.Env, c.Action, c.Lock, c.Isolation, c.Agent, c.Status, c.Digest, int64(c.Limit/time.Second), ts(c.StartedAt))
	if err != nil {
		return c, err
	}
	c.ID, err = res.LastInsertId()
	return c, err
}

// EndCustomRun keeps how run id ended; a run that has ended already is
// left as it is (ErrConflict).
func (s *Store) EndCustomRun(id int64, status string, exit *int, why string, at time.Time) error {
	var e any
	if exit != nil {
		e = *exit
	}
	res, err := s.db.Exec(`UPDATE custom_runs SET status = ?, exit = ?, error = ?, ended_at = ? WHERE id = ? AND status = ?`,
		status, e, why, ts(at), id, RunRunning)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) CustomRun(id int64) (CustomRun, error) {
	c, err := scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM custom_runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// RunFilter narrows CustomRuns; zero values do not.
type RunFilter struct {
	Service   string
	Isolation string
	Running   bool
	Limit     int
}

// CustomRuns are runs, newest first.
func (s *Store) CustomRuns(f RunFilter) ([]CustomRun, error) {
	q := `SELECT ` + runCols + ` FROM custom_runs WHERE 1=1`
	var args []any
	if f.Service != "" {
		q += ` AND service = ?`
		args = append(args, f.Service)
	}
	if f.Isolation != "" {
		q += ` AND isolation = ?`
		args = append(args, f.Isolation)
	}
	if f.Running {
		q += ` AND status = ?`
		args = append(args, RunRunning)
	}
	q += ` ORDER BY id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CustomRun{}
	for rows.Next() {
		c, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PruneCustomRuns forgets the runs that ended before cutoff, and says
// which.
func (s *Store) PruneCustomRuns(cutoff time.Time) ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM custom_runs WHERE status != ? AND ended_at < ?`, RunRunning, ts(cutoff))
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if _, err := s.db.Exec(`DELETE FROM custom_runs WHERE id = ?`, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}
