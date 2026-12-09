package store

import (
	"database/sql"
)

// Attachments: the images sent to agents with their messages. psps keeps
// each once, under its name (its sha256 and extension), on the Mac and in
// the home of each isolation it went to. A row says an agent holds one: its
// conversation shows it, so it stays while the agent does. A fork holds
// what the agent it was forked from held, its conversation being a copy.
const attachmentSchema = `
CREATE TABLE IF NOT EXISTS attachments (
	agent TEXT NOT NULL REFERENCES agents(id),
	name  TEXT NOT NULL,
	PRIMARY KEY (agent, name)
);
CREATE INDEX IF NOT EXISTS attachments_name ON attachments(name);
`

func holdAttachments(tx *sql.Tx, agent string, names []string) error {
	for _, n := range names {
		if _, err := tx.Exec(`INSERT INTO attachments (agent, name) VALUES (?, ?) ON CONFLICT DO NOTHING`, agent, n); err != nil {
			return err
		}
	}
	return nil
}

// Attachments are the names of the images agent holds.
func (s *Store) Attachments(agent string) ([]string, error) {
	rows, err := s.db.Query(`SELECT name FROM attachments WHERE agent = ? ORDER BY name`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AttachmentHeld says whether an agent holds the image name: one in
// isolation (inIso), or any at all.
func (s *Store) AttachmentHeld(name, isolation string) (inIso, anywhere bool, err error) {
	err = s.db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM attachments t JOIN agents a ON a.id = t.agent WHERE t.name = ?1 AND a.isolation = ?2),
		EXISTS (SELECT 1 FROM attachments WHERE name = ?1)`, name, isolation).Scan(&inIso, &anywhere)
	return inIso, anywhere, err
}

// CopyAttachments makes agent to hold what from holds.
func (s *Store) CopyAttachments(from, to string) error {
	_, err := s.db.Exec(`INSERT INTO attachments (agent, name) SELECT ?, name FROM attachments WHERE agent = ? ON CONFLICT DO NOTHING`, to, from)
	return err
}
