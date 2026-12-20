package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) Decide(tx *store.Tx, actor Actor, ticket, text string) (string, error) {
	t, err := ReadTicket(tx, ticket)
	if err != nil {
		return "", err
	}
	if err := f.Permission(tx, actor, "decide", PermissionArgs{Owner: t.Owner}); err != nil {
		return "", err
	}
	if t.Status == "merged" || t.Status == "cancelled" {
		return "", store.Rejected{Reason: ticket + " is " + t.Status}
	}
	if strings.TrimSpace(text) == "" {
		return "", store.Rejected{Reason: "decision needs text"}
	}
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM item WHERE kind='decision' AND state='open' AND ticket=? AND body=? AND created_by=?)", ticket, text, tx.Actor()).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return "no-op", nil
	}
	return addItem(tx, "decision", ticket, text, false)
}

func (f Factory) Ack(tx *store.Tx, actor Actor, target string) (string, error) {
	if err := f.Permission(tx, actor, "ack", PermissionArgs{}); err != nil {
		return "", err
	}
	if target != "all" {
		var kind, state string
		err := tx.QueryRow("SELECT kind,state FROM item WHERE id=?", target).Scan(&kind, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return "", store.NotFound{What: target}
		}
		if err != nil {
			return "", err
		}
		if kind != "decision" && kind != "added" {
			return "", store.Rejected{Reason: target + " is not a decision or added notice"}
		}
		if state != "open" {
			return "no-op", nil
		}
	}
	result, err := tx.Exec("UPDATE item SET state='closed',answered_by=?,answered_at=? WHERE kind IN ('decision','added') AND state='open' AND (?='all' OR id=?)", tx.Actor(), tx.At(), target, target)
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "no-op", nil
	}
	return "applied", nil
}

func clearCompletion(tx *store.Tx, t Ticket, reason string) error {
	status := map[string]string{"done": "assigned", "needs_user": "needs_user", "blocked": "blocked"}[t.Status]
	if status == "" {
		return nil
	}
	if err := cancelTicketSets(tx, t.ID, reason); err != nil {
		return err
	}
	return tx.CAS(t.ID, t.Rev, "status=?, done_pr=NULL, done_ref=NULL, done_head_sha=NULL, done_spec_version=NULL, done_family=NULL, updated_at=?", status, tx.At())
}

func (f Factory) overruleDecision(tx *store.Tx, id, ticket, state string, answer sql.NullString, text, source string) (string, error) {
	if state == "answered" {
		if answer.Valid && answer.String == text {
			return "no-op", nil
		}
		return "", store.Rejected{Reason: id + " is already overruled"}
	}
	if state != "open" && state != "closed" {
		return "", store.Rejected{Reason: id + " is not open"}
	}
	if _, err := tx.Exec("UPDATE item SET state='answered',answer=?,answered_by=?,answered_at=?,answer_source=? WHERE id=?", text, tx.Actor(), tx.At(), source, id); err != nil {
		return "", err
	}
	seen := map[string]bool{}
	var apply func(string) error
	apply = func(target string) error {
		if seen[target] {
			return nil
		}
		seen[target] = true
		t, err := ReadTicket(tx, target)
		if err != nil {
			return err
		}
		if t.Status == "cancelled" {
			var successors string
			err := tx.QueryRow("SELECT value FROM kv WHERE key=?", "replaced_by:"+target).Scan(&successors)
			if errors.Is(err, sql.ErrNoRows) || err == nil && successors == "" {
				return store.Rejected{Reason: target + " is cancelled"}
			}
			if err != nil {
				return err
			}
			for _, next := range strings.Split(successors, ",") {
				if err := apply(next); err != nil {
					return err
				}
			}
			return nil
		}
		if t.Status != "merged" {
			if err := clearCompletion(tx, t, "decision overruled"); err != nil {
				return err
			}
			if err := setKV(tx, "overruled:"+target, tx.At()); err != nil {
				return err
			}
		}
		if t.Owner != "" {
			return tx.Outbox(t.Owner, fmt.Sprintf("%s overruled for %s: %s", id, target, text), "", target)
		}
		return nil
	}
	if err := apply(ticket); err != nil {
		return "", err
	}
	if err := f.ringScheduler(tx, fmt.Sprintf("%s overruled for %s: %s", id, ticket, text), ticket); err != nil {
		return "", err
	}
	return "applied", nil
}

func (f Factory) overruledDecisions(ctx context.Context, ticket string, out io.Writer) error {
	// Walk replacement links backwards so a new owner sees inherited instructions.
	rows, err := f.Store.DB.QueryContext(ctx, `WITH RECURSIVE ancestors(id) AS (
 SELECT ? UNION SELECT substr(k.key,13) FROM kv k JOIN ancestors a
 ON k.key LIKE 'replaced_by:%' AND EXISTS(SELECT 1 FROM json_each('["'||replace(k.value,',','","')||'"]') WHERE value=a.id)
 ) SELECT i.id,i.answer,i.body FROM item i JOIN ancestors a ON a.id=i.ticket
 WHERE i.kind='decision' AND i.state='answered' ORDER BY i.created_at,CAST(substr(i.id,3) AS INTEGER)`, ticket)
	return eachRow(rows, err, func() error {
		var id, answer, body string
		if err := rows.Scan(&id, &answer, &body); err != nil {
			return err
		}
		body = strings.ReplaceAll(body, "\n", " ")
		head := []rune(body)
		if len(head) > 80 {
			head = head[:80]
		}
		_, err := fmt.Fprintf(out, "  %s overruled: %s (decision: %s)\n", id, strings.ReplaceAll(answer, "\n", " "), string(head))
		return err
	})
}
