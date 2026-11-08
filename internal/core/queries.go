package core

import (
	"database/sql"

	"github.com/stilloo/jax/internal/store"
)

// eachRow calls fn for every row and always closes rows.
func eachRow(rows *sql.Rows, err error, fn func() error) error {
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(); err != nil {
			return err
		}
	}
	return rows.Err()
}

// addItem opens the next N-<n> item under the current spec version.
func addItem(tx *store.Tx, kind, ticket, body string, urgent bool) (id string, err error) {
	err = tx.QueryRow("INSERT INTO item(id,kind,ticket,body,spec_version,urgent,created_at,created_by) SELECT 'N-'||(COALESCE(MAX(CAST(substr(id,3) AS INTEGER)),0)+1),?,NULLIF(?,''),?,(SELECT COALESCE(MAX(version),0) FROM spec),?,?,? FROM item RETURNING id", kind, ticket, body, urgent, tx.At(), tx.Actor()).Scan(&id)
	return id, err
}

// Starting assigned work permits other queued assignments; assigning new work does not.
const availableSQL = `COALESCE(agent.stop_for,'')='' AND NOT EXISTS(
    SELECT 1 FROM ticket WHERE owner=agent.name AND (status='in_progress' OR (? AND status='assigned')))
    AND (NOT ? OR (agent.desired='running' AND COALESCE(agent.last_state,'')<>'exited'))`

func available(q SpecReader, name string, assigning bool) (bool, error) {
	var ok bool
	err := q.QueryRow("SELECT "+availableSQL+" FROM agent WHERE name=?", assigning, assigning, name).Scan(&ok)
	return ok, err
}
