package core

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) Answer(tx *store.Tx, actor Actor, id, text, why, source string) (string, error) {
	var kind, state, ticket, body string
	var answer sql.NullString
	err := tx.QueryRow("SELECT kind,state,COALESCE(ticket,''),body,answer FROM item WHERE id=?", id).Scan(&kind, &state, &ticket, &body, &answer)
	if errors.Is(err, sql.ErrNoRows) {
		err = store.NotFound{What: id}
	}
	if err != nil {
		return "", err
	}
	if kind == "proposal" {
		return "", store.Rejected{Reason: "use spec accept or spec reject"}
	}
	if ok, _ := Allowed(actor, "answer", PermissionArgs{ItemKind: kind, Source: source}); !ok {
		return "", store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	if (state == "answered" || state == "closed") && answer.Valid && answer.String == text {
		return "no-op", nil
	}
	if state != "open" {
		return "", store.Rejected{Reason: id + " is not open"}
	}
	next := "closed"
	switch kind {
	case "question", "blocked", "stalled":
		next = "answered"
	case "over_time", "dead", "old_claim_merged":
	default:
		return "", store.Rejected{Reason: "unsupported item kind: " + kind}
	}
	if _, err := tx.Exec("UPDATE item SET state=?,answer=?,answered_by=?,answered_at=?,answer_source=? WHERE id=?", next, text, tx.Actor(), tx.At(), source, id); err != nil {
		return "", err
	}
	if next == "answered" && ticket != "" {
		t, err := ReadTicket(tx, ticket)
		if err != nil {
			return "", err
		}
		var open, changed int
		if err := tx.QueryRow("SELECT count(*) FROM item WHERE ticket=? AND state='open' AND kind IN ('question','blocked','stalled')", ticket).Scan(&open); err != nil {
			return "", err
		}
		if (t.Status == "needs_user" || t.Status == "blocked") && open == 0 {
			if err := tx.QueryRow("SELECT count(*) FROM spec WHERE version>? AND EXISTS(SELECT 1 FROM json_each(affects) WHERE value IN (?, '*'))", t.DoneSpec, ticket).Scan(&changed); err != nil {
				return "", err
			}
			fields := "status='done', updated_at=?"
			if !t.DonePR.Valid || !t.DoneSHA.Valid || !t.DoneSpec.Valid || !t.DoneFamily.Valid || changed > 0 {
				fields = "status='assigned', done_pr=NULL, done_head_sha=NULL, done_spec_version=NULL, done_family=NULL, updated_at=?"
			}
			if err := tx.CAS(ticket, t.Rev, fields, tx.At()); err != nil {
				return "", err
			}
		}
		if t.Owner != "" && t.Status != "merged" && t.Status != "cancelled" {
			if err := tx.Outbox(t.Owner, fmt.Sprintf("%s answered for %s: %s", id, ticket, text), ""); err != nil {
				return "", err
			}
		}
	}
	if actor.Role == "human" && (kind == "question" || kind == "stalled") {
		if why == "" {
			why = text
		}
		fork, _, _ := strings.Cut(body, "\n")
		if err := tx.Taste(id, fork, text, why); err != nil {
			return "", err
		}
	}
	return "applied", nil
}
