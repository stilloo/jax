package core

import (
	"database/sql"

	"github.com/stilloo/jax/internal/store"
)

type workingReader interface {
	SpecReader
	Query(string, ...any) (*sql.Rows, error)
}

func Consumed(q SpecReader, agent string, deliveredID int64) (bool, error) {
	var consumed bool
	err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM log WHERE kind='hook' AND actor=? AND result='prompt' AND id>?)", agent, deliveredID).Scan(&consumed)
	return consumed, err
}
func WorkingIn(q workingReader, agent string) ([]string, error) {
	var tickets []string
	rows, err := q.Query(`WITH latest AS (
 SELECT d.ticket FROM log AS d WHERE d.kind='delivered' AND d.actor=? AND d.ticket IS NOT NULL
 AND d.id>COALESCE((SELECT MAX(id) FROM log WHERE kind='spawn' AND actor=?),0)
 AND EXISTS(SELECT 1 FROM log AS h WHERE h.kind='hook' AND h.actor=d.actor AND h.result='prompt' AND h.id>d.id)
 ORDER BY d.id DESC LIMIT 1)
 SELECT t.id FROM ticket AS t WHERE t.owner=? AND t.status NOT IN ('merged','cancelled')
 AND (t.status='in_progress' OR NOT EXISTS(SELECT 1 FROM latest) OR t.id=(SELECT ticket FROM latest)) ORDER BY t.rowid`, agent, agent, agent)
	err = eachRow(rows, err, func() error { var id string; err := rows.Scan(&id); tickets = append(tickets, id); return err })
	return tickets, err
}
func replayDoorbells(tx *store.Tx, agent string, boundary int64) error {
	rows, err := tx.Query(`SELECT o.text,COALESCE(o.needs_worktree,''),d.ticket FROM log AS d JOIN outbox AS o ON o.id=json_extract(d.detail,'$.outbox')
 WHERE d.kind='delivered' AND d.actor=? AND d.ticket IS NOT NULL AND d.id>?
 AND NOT EXISTS(SELECT 1 FROM log AS h WHERE h.kind='hook' AND h.actor=d.actor AND h.result='prompt' AND h.id>d.id) ORDER BY d.id`, agent, boundary)
	return eachRow(rows, err, func() error {
		var text, worktree, ticket string
		if err := rows.Scan(&text, &worktree, &ticket); err != nil {
			return err
		}
		return tx.Outbox(agent, text, worktree, ticket)
	})
}
