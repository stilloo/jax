package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

type EarlyReviewBase struct {
	Claim int
	Head  string
	Err   error
}

// PrepareEarlyReview resolves the pushed claim head before the write lock.
func (f Factory) PrepareEarlyReview(ctx context.Context, ticket string) EarlyReviewBase {
	t, err := ReadTicket(f.Store.DB, ticket)
	base := EarlyReviewBase{Claim: t.Claim, Err: err}
	if err != nil {
		return base
	}
	branch, err := f.TicketBranch(f.Store.DB, ticket, t.Claim)
	if err != nil {
		base.Err = err
		return base
	}
	data, err := repoGit(ctx, f.Store.RepoPath, "ls-remote", "origin", "refs/heads/"+branch)
	base.Err = err
	if fields := strings.Fields(string(data)); len(fields) > 0 {
		base.Head = fields[0]
	}
	return base
}

func (f Factory) EarlyReview(tx *store.Tx, actor Actor, ticket, family string, base EarlyReviewBase) (string, error) {
	t, err := ReadTicket(tx, ticket)
	if err != nil {
		return "", err
	}
	if err := f.Permission(tx, actor, "review early", PermissionArgs{Owner: t.Owner}); err != nil {
		return "", err
	}
	resident, err := f.ResidentReviews(tx)
	if err != nil {
		return "", err
	}
	if !resident {
		return "", store.Rejected{Reason: "early reviews need resident reviewers"}
	}
	rework := false
	if t.Status == "done" {
		if err := tx.QueryRow(`SELECT EXISTS(
 SELECT 1 FROM review_round r JOIN ticket t ON t.id=r.ticket
 WHERE r.ticket=? AND r.claim=?
 AND r.round=(SELECT MAX(round) FROM review_round WHERE ticket=r.ticket AND claim=r.claim)
 AND r.verdict='continue' AND t.done_head_sha=r.head_sha AND r.head_sha<>?
 AND NOT EXISTS(SELECT 1 FROM review_set s WHERE s.ticket=r.ticket AND s.claim=r.claim
                AND s.round>r.round AND s.state IN ('open','complete'))
)`, ticket, t.Claim, base.Head).Scan(&rework); err != nil {
			return "", err
		}
	}
	if t.Status != "in_progress" && !rework {
		return "", store.Rejected{Reason: fmt.Sprintf("%s is %s; early reviews are for work in progress", ticket, t.Status)}
	}
	var ownerFamily sql.NullString
	if err := tx.QueryRow("SELECT family FROM agent WHERE name=?", t.Owner).Scan(&ownerFamily); err != nil {
		return "", err
	}
	if !ownerFamily.Valid {
		if a, ok := f.Config.Agent(t.Owner); ok {
			ownerFamily.String = a.Family
		}
	}
	pool := map[string]bool{}
	for _, a := range f.Config.Agents {
		if a.Role == "reviewer" {
			pool[a.Family] = true
		}
	}
	var families []string
	for name := range pool {
		if name != ownerFamily.String {
			families = append(families, name)
		}
	}
	sort.Strings(families)
	if len(families) == 0 {
		return "", store.Rejected{Reason: "no reviewer of another family than " + ownerFamily.String + " is configured"}
	}
	if family == "" {
		family = families[0]
	} else if !pool[family] {
		return "", store.Rejected{Reason: "no reviewer of family " + family + " is configured"}
	}
	if base.Err != nil {
		return "", base.Err
	}
	if base.Claim != t.Claim {
		return "", store.Retry{}
	}
	if base.Head == "" {
		branch, err := f.TicketBranch(tx, ticket, t.Claim)
		if err != nil {
			return "", err
		}
		return "", store.Rejected{Reason: "nothing pushed to " + branch}
	}
	var sha string
	if err := tx.QueryRow("SELECT base_sha FROM assignment WHERE ticket=? AND claim=?", ticket, t.Claim).Scan(&sha); err != nil {
		return "", err
	}
	if base.Head == sha {
		return "", store.Rejected{Reason: fmt.Sprintf("nothing pushed since claim %d's base", t.Claim)}
	}
	var id string
	err = tx.QueryRow("SELECT id FROM review_set WHERE ticket=? AND claim=? AND round=0 AND state='open'", ticket, t.Claim).Scan(&id)
	if err == nil {
		return "", store.Rejected{Reason: fmt.Sprintf("early review %s of %s is still open", id, ticket)}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	idea, err := ticketReviewIdea(tx, ticket)
	if err != nil {
		return "", err
	}
	version, _, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	err = tx.QueryRow(`INSERT INTO review_set(id,subject,idea,round,ticket,claim,head_sha,path,per_family,spec_version,base_sha,requested_by,requested_at) SELECT 'RS-'||(COALESCE(MAX(CAST(substr(id,4) AS INTEGER)),0)+1),?,?,0,?,?,?,NULL,1,?,?,?,? FROM review_set RETURNING id`, ticket, idea, ticket, t.Claim, base.Head, version, sha, actor.Name, tx.At()).Scan(&id)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO review_request(id,set_id,family,lens) SELECT 'RV-'||(COALESCE(MAX(CAST(substr(id,4) AS INTEGER)),0)+1),?,?,NULL FROM review_request`, id, family); err != nil {
		return "", err
	}
	return reviewSetIDs(tx, id)
}

func recordEarlyReview(tx *store.Tx, set, reviewer, verdict string) error {
	var ticket, head, requester string
	if err := tx.QueryRow("UPDATE review_set SET state='recorded' WHERE id=? AND state='open' RETURNING ticket,head_sha,requested_by", set).Scan(&ticket, &head, &requester); err != nil {
		return err
	}
	body := fmt.Sprintf("early review %s of %s at %s (advisory, not a review round):\n%s", set, ticket, head, verdict)
	_, err := newMessage(tx, reviewer, requester, ticket, body, "", nil, false)
	return err
}

func cancelClaimEarlySets(tx *store.Tx, ticket string, claim int, reason string) error {
	rows, err := tx.Query("SELECT id FROM review_set WHERE ticket=? AND claim=? AND round=0 AND state='open' ORDER BY rowid", ticket, claim)
	var ids []string
	if err := eachRow(rows, err, func() error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}); err != nil {
		return err
	}
	for _, id := range ids {
		if err := cancelReviewSet(tx, id, reason); err != nil {
			return err
		}
	}
	return nil
}
