package core

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) Answer(tx *store.Tx, actor Actor, id, text, why, source string, rules ...string) (string, error) {
	var kind, state, ticket, body string
	var answer sql.NullString
	err := tx.QueryRow("SELECT kind,state,COALESCE(ticket,''),body,answer FROM item WHERE id=?", id).Scan(&kind, &state, &ticket, &body, &answer)
	if errors.Is(err, sql.ErrNoRows) {
		err = store.NotFound{What: id}
	}
	if err != nil {
		return "", err
	}
	if len(rules) > 0 && rules[0] != "" {
		if kind != "question" || source != "" {
			return "", store.Rejected{Reason: "rule applies to questions and cannot be combined with source"}
		}
		var active int
		if err := tx.QueryRow("SELECT count(*) FROM taste WHERE rule=?", rules[0]).Scan(&active); err != nil {
			return "", err
		}
		if active == 0 {
			return "", store.Rejected{Reason: "taste rule is not active"}
		}
		source = "rule:" + rules[0]
	}
	if kind == "proposal" || kind == "tickets" {
		return "", store.Rejected{Reason: "use spec accept or spec reject"}
	}
	if kind == "added" {
		return "", store.Rejected{Reason: "use jax ack"}
	}
	if ok, _ := Allowed(actor, "answer", PermissionArgs{ItemKind: kind, Source: source}); !ok {
		return "", store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	if kind == "decision" {
		return f.overruleDecision(tx, id, ticket, state, answer, text, source)
	}
	if (state == "answered" || state == "closed") && answer.Valid && answer.String == text {
		return "no-op", nil
	}
	if state != "open" {
		return "", store.Rejected{Reason: id + " is not open"}
	}
	next := "closed"
	if kind == "question" || kind == "blocked" || kind == "stalled" {
		next = "answered"
	}
	if _, err := tx.Exec("UPDATE item SET state=?,answer=?,answered_by=?,answered_at=?,answer_source=? WHERE id=?", next, text, tx.Actor(), tx.At(), source, id); err != nil {
		return "", err
	}
	if next == "answered" && ticket != "" {
		t, err := ReadTicket(tx, ticket)
		if err != nil {
			return "", err
		}
		var open int
		if err := tx.QueryRow("SELECT count(*) FROM item WHERE ticket=? AND state='open' AND kind IN ('question','blocked','stalled')", ticket).Scan(&open); err != nil {
			return "", err
		}
		if (t.Status == "needs_user" || t.Status == "blocked") && open == 0 {
			changed, err := changedAfter(tx, ticket, int(t.DoneSpec.Int64))
			if err != nil {
				return "", err
			}
			fields := "status='done', updated_at=?"
			if !t.DoneRef.Valid || !t.DoneSHA.Valid || !t.DoneSpec.Valid || !t.DoneFamily.Valid || changed {
				fields = "status='assigned', done_pr=NULL, done_ref=NULL, done_head_sha=NULL, done_spec_version=NULL, done_family=NULL, updated_at=?"
				if err := cancelTicketSets(tx, ticket, "completion cleared by answer"); err != nil {
					return "", err
				}
			}
			if err := tx.CAS(ticket, t.Rev, fields, tx.At()); err != nil {
				return "", err
			}
		}
		if t.Owner != "" && t.Status != "merged" && t.Status != "cancelled" {
			if err := tx.Outbox(t.Owner, fmt.Sprintf("%s answered for %s: %s", id, ticket, text), "", ticket); err != nil {
				return "", err
			}
		}
	}
	if next == "answered" && kind == "question" && ticket == "" {
		var asker string
		if err := tx.QueryRow("SELECT created_by FROM item WHERE id=?", id).Scan(&asker); err != nil {
			return "", err
		}
		architects, err := f.ArchitectHomes(tx)
		if err != nil {
			return "", err
		}
		if _, ok := architects[asker]; ok {
			if err := tx.Outbox(asker, fmt.Sprintf("%s answered: %s", id, text), "", ""); err != nil {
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
	if kind == "scheduler" {
		if err := f.ringScheduler(tx, fmt.Sprintf("%s answered: %s", id, text), ticket); err != nil {
			return "", err
		}
	}
	return "applied", nil
}
