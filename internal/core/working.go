package core

import (
	"database/sql"
	"slices"

	"github.com/stilloo/jax/internal/store"
)

type workingReader interface {
	Query(string, ...any) (*sql.Rows, error)
}

const consumedSQL = `EXISTS(SELECT 1 FROM log AS h WHERE h.kind='hook' AND h.actor=d.actor AND h.result='prompt' AND h.id>json_extract(d.detail,'$.marker'))`

func WorkingIn(q workingReader, agent string) ([]string, error) {
	var tickets []string
	rows, err := q.Query(`WITH latest AS (
 SELECT d.ticket FROM log AS d WHERE d.kind='delivered' AND d.actor=? AND d.ticket IS NOT NULL
 AND d.id>COALESCE((SELECT MAX(id) FROM log WHERE kind='spawn' AND actor=?),0)
 AND `+consumedSQL+`
 ORDER BY d.id DESC LIMIT 1)
 SELECT t.id FROM ticket AS t WHERE t.owner=? AND t.status NOT IN ('merged','cancelled')
 AND (t.status='in_progress' OR NOT EXISTS(SELECT 1 FROM latest) OR t.id=(SELECT ticket FROM latest)) ORDER BY t.rowid`, agent, agent, agent)
	err = eachRow(rows, err, func() error { var id string; err := rows.Scan(&id); tickets = append(tickets, id); return err })
	return tickets, err
}

// workingOn reports whether owner is still working in ticket id.
func workingOn(q workingReader, owner, id string) (bool, error) {
	if owner == "" {
		return false, nil
	}
	working, err := WorkingIn(q, owner)
	return slices.Contains(working, id), err
}
func stopFor(tx *store.Tx, agent, value, text string) error {
	if _, err := tx.Exec("UPDATE agent SET stop_for=? WHERE name=?", value, agent); err != nil {
		return err
	}
	return tx.Outbox(agent, text, "", "")
}
func replayDoorbells(tx *store.Tx, agent string, boundary int64) error {
	rows, err := tx.Query(`SELECT o.text,COALESCE(o.needs_worktree,''),d.ticket FROM log AS d JOIN outbox AS o ON o.id=json_extract(d.detail,'$.outbox')
 WHERE d.kind='delivered' AND d.actor=? AND d.ticket IS NOT NULL AND d.id>?
 AND NOT `+consumedSQL+`
 AND EXISTS(SELECT 1 FROM ticket t WHERE t.id=d.ticket AND t.owner=d.actor AND t.status NOT IN ('merged','cancelled')) ORDER BY d.id`, agent, boundary)
	return eachRow(rows, err, func() error {
		var text, worktree, ticket string
		if err := rows.Scan(&text, &worktree, &ticket); err != nil {
			return err
		}
		return tx.Outbox(agent, text, worktree, ticket)
	})
}
