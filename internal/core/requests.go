package core

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

type RequestArgs struct {
	Claim, PR, Version int
	SHA, Question      string
	Urgent             bool
	Options            []string
}

func (f Factory) Request(tx *store.Tx, op, id string, args RequestArgs) (string, error) {
	t, err := ReadTicket(tx, id)
	if err != nil {
		return "", err
	}
	if t.Owner != tx.Actor() || t.Claim != args.Claim {
		return "", store.Rejected{Reason: "not current owner or claim"}
	}
	if op == "start" && t.Status == "in_progress" || op == "done" && t.Status == "done" && t.DonePR.Valid && int(t.DonePR.Int64) == args.PR && t.DoneSHA.Valid && t.DoneSHA.String == args.SHA || op == "reread" && t.SpecRead == args.Version {
		return "no-op", nil
	}
	if err := f.EnsureAgents(tx); err != nil {
		return "", err
	}
	version, _, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	if op == "start" || op == "done" {
		stale, _, err := Stale(tx, id)
		if err != nil {
			return "", err
		}
		if stale {
			return "", store.Rejected{Reason: "ticket is stale"}
		}
	}
	fields := ""
	var values []any
	switch op {
	case "start":
		if t.Status != "assigned" {
			return "", store.Rejected{Reason: "ticket is not assigned"}
		}
		var busy int
		var stop sql.NullString
		if err := tx.QueryRow("SELECT count(*) FROM ticket WHERE owner=? AND status='in_progress' AND id<>?", t.Owner, id).Scan(&busy); err != nil {
			return "", err
		}
		if err := tx.QueryRow("SELECT stop_for FROM agent WHERE name=?", t.Owner).Scan(&stop); err != nil {
			return "", err
		}
		if busy > 0 || stop.String != "" {
			return "", store.Rejected{Reason: "worker has other work or a pending stop"}
		}
		fields = "status='in_progress', started_at=?"
		values = []any{tx.At()}
	case "done":
		if t.Status != "in_progress" && t.Status != "done" {
			return "", store.Rejected{Reason: "ticket is not in progress or done"}
		}
		var family sql.NullString
		if err := tx.QueryRow("SELECT family FROM agent WHERE name=?", t.Owner).Scan(&family); err != nil {
			return "", err
		}
		if !family.Valid {
			return "", store.Rejected{Reason: "agent has no recorded family"}
		}
		fields = "status='done', done_pr=?, done_head_sha=?, done_spec_version=?, done_family=?"
		values = []any{args.PR, args.SHA, version, family.String}
		result, err := tx.Exec("UPDATE assignment SET pr=? WHERE ticket=? AND claim=?", args.PR, id, args.Claim)
		if err != nil {
			return "", err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return "", err
		}
		if n != 1 {
			return "", store.NotFound{What: "assignment"}
		}
	case "needs-user":
		if t.Status != "in_progress" && t.Status != "done" {
			return "", store.Rejected{Reason: "ticket is not in progress or done"}
		}
		var next int
		if err := tx.QueryRow("SELECT COALESCE(MAX(CAST(substr(id,3) AS INTEGER)),0)+1 FROM item").Scan(&next); err != nil {
			return "", err
		}
		body := args.Question
		for i, option := range args.Options {
			body += fmt.Sprintf("\n%d. %s", i+1, option)
		}
		if _, err := tx.Exec("INSERT INTO item(id,kind,ticket,body,spec_version,urgent,created_at,created_by) VALUES(?,'question',?,?,?,?,?,?)", fmt.Sprintf("N-%d", next), id, body, version, args.Urgent, tx.At(), tx.Actor()); err != nil {
			return "", err
		}
		fields = "status='needs_user'"
	case "reread":
		if t.Status == "merged" || t.Status == "cancelled" || args.Version != version {
			return "", store.Rejected{Reason: "reread requires a live ticket and current version"}
		}
		fields = "spec_read=?"
		values = []any{args.Version}
	default:
		return "", store.Rejected{Reason: "unknown request: " + op}
	}
	values = append(values, tx.At())
	return "applied", tx.CAS(id, t.Rev, strings.Join([]string{fields, "updated_at=?"}, ", "), values...)
}
