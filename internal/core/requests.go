package core

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

type RequestArgs struct {
	Claim, Version     int
	Ref, SHA, Question string
	Urgent             bool
	Options            []string
}

func (f Factory) Request(tx *store.Tx, actor Actor, op, id string, args RequestArgs) (string, error) {
	t, err := ReadTicket(tx, id)
	if err != nil {
		return "", err
	}
	if ok, _ := Allowed(actor, "req "+op, PermissionArgs{Owner: t.Owner, Claim: args.Claim, CurrentClaim: t.Claim}); !ok {
		return "", store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	if op == "start" || op == "done" {
		pending, err := setupPending(tx, id, args.Claim)
		if err != nil {
			return "", err
		}
		if pending {
			return "", store.Rejected{Reason: "claim is setting up"}
		}
	}
	if op == "start" && t.Status == "in_progress" || op == "done" && t.Status == "done" && t.DoneRef.Valid && t.DoneRef.String == args.Ref && t.DoneSHA.Valid && t.DoneSHA.String == args.SHA || op == "reread" && t.SpecRead == args.Version {
		if op == "done" {
			if err := cancelClaimEarlySets(tx, id, args.Claim, "ticket done"); err != nil {
				return "", err
			}
		}
		return "no-op", nil
	}
	if op == "blocked" && t.Status == "blocked" {
		var same int
		if err := tx.QueryRow("SELECT count(*) FROM item WHERE ticket=? AND kind='blocked' AND state='open' AND body=?", id, args.Question).Scan(&same); err != nil {
			return "", err
		}
		if same > 0 {
			return "no-op", nil
		}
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
		if ok, err := available(tx, t.Owner, false); err != nil {
			return "", err
		} else if !ok {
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
		if args.Ref == "" || args.SHA == "" {
			return "", store.Rejected{Reason: "ref and sha are required"}
		}
		var pr any
		if n, err := strconv.Atoi(args.Ref); err == nil {
			pr = n
		}
		fields = "status='done', done_pr=?, done_ref=?, done_head_sha=?, done_spec_version=?, done_family=?"
		values = []any{pr, args.Ref, args.SHA, version, family.String}
		if _, err := tx.Exec("UPDATE assignment SET pr=?,ref=?,head=? WHERE ticket=? AND claim=?", pr, args.Ref, args.SHA, id, args.Claim); err != nil {
			return "", err
		}
		dispatcher, err := f.dispatcher(tx)
		if err != nil {
			return "", err
		}
		if dispatcher != "" {
			if err := tx.Outbox(dispatcher, fmt.Sprintf("%s done at %s (%s); review it", id, args.SHA, args.Ref), "", id); err != nil {
				return "", err
			}
		}
	case "needs-user", "blocked":
		if t.Status != "in_progress" && t.Status != "done" {
			return "", store.Rejected{Reason: "ticket is not in progress or done"}
		}
		body := questionBody(args.Question, args.Options)
		kind, status := "question", "needs_user"
		if op == "blocked" {
			kind, status = "blocked", "blocked"
		}
		if _, err := addItem(tx, kind, id, body, args.Urgent); err != nil {
			return "", err
		}
		fields = "status=?"
		values = []any{status}
	case "reread":
		if t.Status == "merged" || t.Status == "cancelled" || args.Version != version {
			return "", store.Rejected{Reason: "reread requires a live ticket and current version"}
		}
		fields = "spec_read=?"
		values = []any{args.Version}
	}
	if op == "done" || (t.Status == "done" && (op == "blocked" || op == "needs-user")) {
		if err := cancelTicketSets(tx, id, "ticket "+op); err != nil {
			return "", err
		}
	}
	values = append(values, tx.At())
	return "applied", tx.CAS(id, t.Rev, strings.Join([]string{fields, "updated_at=?"}, ", "), values...)
}
