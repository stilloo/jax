package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/forge"
	"github.com/stilloo/jax/internal/store"
)

var readySleep = time.Sleep

func (f Factory) forge(ctx context.Context, op string, req, resp any) error {
	return forge.Call(ctx, f.Config.Forge, f.Config.ForgeEnv, op, req, resp)
}
func readyRetry(call func() string) {
	for n := 0; n <= 3; n++ {
		if n > 0 {
			readySleep(5 * time.Second)
		}
		if call() != "unknown" {
			return
		}
	}
}
func (f Factory) Ready(ctx context.Context, actor Actor, id string, out, stderr io.Writer) (int, error) {
	names := [6]string{"claim and ref current", "head current", "spec current", "review accepted", "cross-family", "checks"}
	var pass [6]bool
	reasons := [6]string{"no ticket", "no ticket", "no ticket", "no ticket", "no ticket", "no ticket"}
	var t Ticket
	head, ref := "", ""
	err := f.Store.DB.QueryRowContext(ctx, "SELECT id FROM ticket WHERE id=? AND status='done' AND COALESCE(done_ref,CAST(done_pr AS TEXT))<>''", id).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil {
		t, err = ReadTicket(f.Store.DB, id)
		if err != nil {
			return 0, err
		}
		ref = t.DoneRef.String
		pass[0], reasons[0] = true, "current claim and ref"
		var base string
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT base_sha FROM assignment WHERE ticket=? AND claim=?", id, t.Claim).Scan(&base); err != nil {
			return 0, err
		}
		landed := contract.ForgeLandedResp{State: "unknown"}
		if t.DoneSHA.String != "" {
			readyRetry(func() string {
				f.forge(ctx, "landed", contract.ForgeLandedReq{Repo: f.Store.RepoPath, Ref: ref, Head: t.DoneSHA.String, Base: base}, &landed)
				return landed.State
			})
		}
		head = landed.Head
		pass[1] = landed.State == "open" && t.DoneSHA.Valid && head == t.DoneSHA.String
		reasons[1] = "head matches completion"
		if !pass[1] {
			reasons[1] = "head differs from completion; resubmit req done"
		}
		switch landed.State {
		case "landed":
			reasons[1] = "already landed"
		case "closed":
			reasons[1] = "closed"
		case "unknown":
			reasons[1] = "unknown, retry"
		}
		changed, err := changedAfter(f.Store.DB, id, int(t.DoneSpec.Int64))
		if err != nil {
			return 0, err
		}
		pass[2] = !changed
		reasons[2] = "spec current"
		if changed {
			reasons[2] = "completion spec is obsolete"
		}
		var verdict, reviewHead, families string
		var version int
		err = f.Store.DB.QueryRowContext(ctx, "SELECT verdict,spec_version,head_sha,families FROM review_round WHERE ticket=? AND claim=? ORDER BY round DESC LIMIT 1", id, t.Claim).Scan(&verdict, &version, &reviewHead, &families)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		reasons[3] = "no accepted review"
		reasons[4] = "no accepted review"
		if err == nil {
			changed, err := changedAfter(f.Store.DB, id, version)
			if err != nil {
				return 0, err
			}
			pass[3] = verdict == "accepted" && !changed
			if verdict == "accepted" {
				reasons[3] = "accepted"
			}
			if changed {
				reasons[3] = "review spec is obsolete"
			}
			commits := "commits since review unknown"
			if head != "" {
				if _, err := repoGit(ctx, f.Store.RepoPath, "fetch", "-q", "origin"); err == nil {
					if count, err := repoGit(ctx, f.Store.RepoPath, "rev-list", "--count", reviewHead+".."+head); err == nil {
						if n, err := strconv.Atoi(strings.TrimSpace(string(count))); err == nil {
							commits = ""
							if n > 0 {
								commits = fmt.Sprintf("%d commits since review", n)
							}
						}
					}
				}
			}
			if commits != "" {
				reasons[3] += "; " + commits
			}
			var judged []string
			if err := json.Unmarshal([]byte(families), &judged); err != nil {
				reasons[4] = "invalid reviewer families"
			} else {
				reasons[4] = "reviewer family matches completion"
				for _, family := range judged {
					if verdict == "accepted" && t.DoneFamily.Valid && family != "" && family != t.DoneFamily.String {
						pass[4] = true
						reasons[4] = "different reviewer family"
					}
				}
			}
		}
		var checks contract.ForgeChecksResp
		readyRetry(func() string {
			f.forge(ctx, "checks", contract.ForgeChecksReq{Repo: f.Store.RepoPath, Ref: ref, Head: head}, &checks)
			return checks.State
		})
		if checks.State == "unknown" {
			checks.Detail = "unknown, retry"
		}
		pass[5], reasons[5] = checks.State == "green", checks.Detail
	}
	result, description, code := "pass", "all checks pass", 0
	for i, ok := range pass {
		label := "PASS"
		if !ok {
			label = "FAIL"
			if code == 0 {
				description = reasons[i]
			}
			result, code = "fail", 3
		}
		if i == 5 && t.ID == "" {
			label = "SKIP"
		}
		fmt.Fprintf(out, "%s %d %s: %s\n", label, i+1, names[i], strings.Join(strings.Fields(reasons[i]), " "))
	}
	detail, _ := json.Marshal(map[string]string{"ref": ref, "head": head})
	if err := f.Store.Bookkeep(ctx, store.Request{Actor: actor.Name, Command: "ready", Ticket: t.ID, Claim: t.Claim}, func(tx *store.Tx) error { return tx.Log("gate", result, string(detail)) }); err != nil {
		return 0, err
	}
	if t.ID != "" {
		err := f.forge(ctx, "verdict", contract.ForgeVerdictReq{Repo: f.Store.RepoPath, Ref: ref, Head: head, Ticket: t.ID, SpecVersion: int(t.DoneSpec.Int64), Result: result, Text: description}, &struct{}{})
		if err != nil {
			fmt.Fprintln(stderr, "warning: forge verdict:", strings.Join(strings.Fields(err.Error()), " "))
		}
	}
	return code, nil
}
