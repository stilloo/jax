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

	"github.com/stilloo/jax/internal/gh"
	"github.com/stilloo/jax/internal/store"
)

var readySleep = time.Sleep

func (f Factory) Ready(ctx context.Context, actor Actor, number int, out, stderr io.Writer) (int, error) {
	pr, viewErr := gh.View(ctx, f.Store.RepoPath, number)
	for retries := 0; viewErr == nil && pr.Mergeable == "UNKNOWN" && retries < 3; retries++ {
		readySleep(5 * time.Second)
		var next gh.PR
		next, viewErr = gh.View(ctx, f.Store.RepoPath, number)
		if viewErr == nil {
			pr = next
		}
	}
	names := [6]string{"claim and PR current", "head current", "spec current", "review accepted", "cross-family", "GitHub"}
	var pass [6]bool
	reasons := [6]string{"no ticket", "no ticket", "no ticket", "no ticket", "no ticket", "CI green and mergeable"}
	var t Ticket
	var id string
	err := f.Store.DB.QueryRowContext(ctx, "SELECT id FROM ticket WHERE status='done' AND done_pr=? ORDER BY id LIMIT 1", number).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil {
		t, err = ReadTicket(f.Store.DB, id)
		if err != nil {
			return 0, err
		}
		pass[0] = t.Status == "done" && t.DonePR.Valid && t.DonePR.Int64 == int64(number)
		reasons[0] = "current claim and PR"
		if viewErr != nil {
			pass[0] = false
			reasons[0] = "provenance unknown: " + viewErr.Error()
		} else {
			line := fmt.Sprintf("Produced by jax, ticket %s, spec v%d", id, t.DoneSpec.Int64)
			if !strings.Contains("\n"+strings.ReplaceAll(pr.Body, "\r\n", "\n")+"\n", "\n"+line+"\n") {
				if err := gh.Edit(ctx, f.Store.RepoPath, number, pr.Body+"\n\n"+line); err != nil {
					pass[0] = false
					reasons[0] = err.Error()
				}
			}
		}
		pass[1] = viewErr == nil && t.DoneSHA.Valid && pr.HeadRefOID == t.DoneSHA.String
		reasons[1] = "head matches completion"
		if !pass[1] {
			reasons[1] = "head differs from completion; resubmit req done"
		}
		if viewErr != nil {
			reasons[1] = "head unknown: " + viewErr.Error()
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
			if pr.HeadRefOID != "" {
				if _, err := repoGit(ctx, f.Store.RepoPath, "fetch", "-q", "origin"); err == nil {
					if count, err := repoGit(ctx, f.Store.RepoPath, "rev-list", "--count", reviewHead+".."+pr.HeadRefOID); err == nil {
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
	}
	pass[5] = viewErr == nil && pr.Mergeable == "MERGEABLE"
	if viewErr != nil {
		reasons[5] = viewErr.Error()
	} else if pr.Mergeable == "UNKNOWN" {
		reasons[5] = "unknown, retry"
	} else if pr.Mergeable != "MERGEABLE" {
		reasons[5] = "PR is not mergeable"
	}
	for _, check := range pr.StatusCheckRollup {
		conclusion := check.Conclusion
		if conclusion == "" {
			conclusion = check.State
		}
		if conclusion != "SUCCESS" && conclusion != "NEUTRAL" && conclusion != "SKIPPED" {
			pass[5] = false
			if viewErr == nil && pr.Mergeable != "UNKNOWN" {
				reasons[5] = "CI is not green"
			}
		}
	}
	result, status, description, code := "pass", "success", "all checks pass", 0
	for i, ok := range pass {
		label := "PASS"
		if !ok {
			label = "FAIL"
			if code == 0 {
				description = fmt.Sprintf("check %d %s", i+1, names[i])
			}
			result, status, code = "fail", "failure", 3
		}
		fmt.Fprintf(out, "%s %d %s: %s\n", label, i+1, names[i], strings.Join(strings.Fields(reasons[i]), " "))
	}
	detail, _ := json.Marshal(struct {
		PR   int    `json:"pr"`
		Head string `json:"head"`
	}{number, pr.HeadRefOID})
	if err := f.Store.Bookkeep(ctx, store.Request{Actor: actor.Name, Command: "ready", Ticket: t.ID, Claim: t.Claim}, func(tx *store.Tx) error { return tx.Log("gate", result, string(detail)) }); err != nil {
		return 0, err
	}
	if pr.HeadRefOID == "" {
		fmt.Fprintln(stderr, "warning: ready status head unknown")
	} else if err := gh.Status(ctx, f.Store.RepoPath, pr.HeadRefOID, status, description); err != nil {
		fmt.Fprintln(stderr, "warning:", strings.Join(strings.Fields(err.Error()), " "))
	}
	return code, nil
}
