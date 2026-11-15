package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/store"
)

// lightProcess marks a spec the human froze for the light process: the
// architect writes the line and the human approves it with the freeze.
var lightProcess = regexp.MustCompile(`(?m)^Process: light[ \t]*$`)

const autoMergeCommand = "pass auto merge"

// autoMergeGate is the ready gate the pass reruns before an auto merge.
var autoMergeGate = Factory.Ready

// passAutoMerges lands ready tickets of a light-process spec itself when the
// forge offers a merge. Every other ready ticket waits for the human. A
// listed gate can be stale, so the pass reruns the whole ready gate first and
// merges only the head that gate passed. Each head gets one decided attempt:
// a refusal leaves the ref for the human, while an unknown result is retried
// on a later pass. Merge detection later in the same pass records a merge.
func (f Factory) passAutoMerges(ctx context.Context) error {
	ready, err := needsYou(ctx, f.Store.DB)
	if err != nil {
		return err
	}
	var candidates []ReadyRef
	for _, ref := range ready.Ready {
		var text string
		err := f.Store.DB.QueryRowContext(ctx, "SELECT s.text FROM spec AS s JOIN ticket AS t ON s.version=t.done_spec_version WHERE t.id=?", ref.Ticket).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !lightProcess.MatchString(text) {
			continue
		}
		if err != nil {
			return err
		}
		var tried int
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT count(*) FROM log WHERE command=? AND ticket=? AND result IN ('merged','refused') AND json_extract(detail,'$.head')=?", autoMergeCommand, ref.Ticket, ref.Head).Scan(&tried); err != nil {
			return err
		}
		if tried == 0 {
			candidates = append(candidates, ref)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	var caps contract.CapabilitiesResp
	if err := f.forge(ctx, "capabilities", struct{}{}, &caps); err != nil {
		return f.passFailure(ctx, "forge capabilities", err)
	}
	if !slices.Contains(caps.Ops, "merge") {
		return nil
	}
	for _, ref := range candidates {
		before, err := mergeAuthority(ctx, f.Store.DB, ref.Ticket)
		if err != nil {
			return err
		}
		if code, err := autoMergeGate(f, ctx, Actor{"pass", "pass"}, ref.Ticket, io.Discard, io.Discard); err != nil || code != 0 {
			if err != nil {
				return err
			}
			continue
		}
		// Assignment, completion, review and spec writes do not take the pass
		// lock, so anything that moved during the gate voids it. The check
		// sits right before the push to keep that window to the push itself.
		after, err := mergeAuthority(ctx, f.Store.DB, ref.Ticket)
		if err != nil {
			return err
		}
		if after != before || after.head != ref.Head || after.ref != ref.Ref {
			continue
		}
		var merged contract.ForgeMergeResp
		if err := f.forge(ctx, "merge", contract.ForgeMergeReq{Repo: f.Store.RepoPath, Ref: ref.Ref, Head: ref.Head}, &merged); err != nil {
			merged = contract.ForgeMergeResp{State: "unknown", Detail: strings.Join(strings.Fields(err.Error()), " ")}
		}
		detail, _ := json.Marshal(map[string]string{"ref": ref.Ref, "head": ref.Head, "detail": merged.Detail})
		req := store.Request{Actor: "pass", Command: autoMergeCommand, Ticket: ref.Ticket, Claim: after.claim}
		if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error { return tx.Log("side_effect", merged.State, string(detail)) }); err != nil {
			return err
		}
	}
	return nil
}

// authority is what a passing ready gate vouched for: the ticket's revision
// and completion, its latest review round, and the newest spec version.
type authority struct {
	status, ref, head string
	claim, rev, round int
	spec              int
}

func mergeAuthority(ctx context.Context, db *sql.DB, id string) (authority, error) {
	var a authority
	err := db.QueryRowContext(ctx, "SELECT t.status,COALESCE(t.done_ref,CAST(t.done_pr AS TEXT),''),COALESCE(t.done_head_sha,''),t.claim,t.rev,(SELECT COALESCE(MAX(round),0) FROM review_round WHERE ticket=t.id AND claim=t.claim),(SELECT COALESCE(MAX(version),0) FROM spec) FROM ticket AS t WHERE t.id=?", id).Scan(&a.status, &a.ref, &a.head, &a.claim, &a.rev, &a.round, &a.spec)
	return a, err
}
