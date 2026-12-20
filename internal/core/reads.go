package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) Read(ctx context.Context, actor Actor, name, ticket string, asJSON bool, out io.Writer) error {
	if err := f.Permission(f.Store.DB, actor, name, PermissionArgs{}); err != nil {
		return err
	}
	if name == "needs-you" {
		return f.digest(ctx, actor, asJSON, out)
	}

	owner := ""
	if name == "whoami" {
		fmt.Fprintln(out, actor.Name)
		if actor.Role == "human" {
			return f.brief(ctx, out)
		}
		mode := "subprocess"
		resident, err := f.ResidentReviews(f.Store.DB)
		if err != nil {
			return err
		}
		if resident {
			mode = "resident"
		}
		fmt.Fprintln(out, "reviews:", mode)
		if err := f.scheduleBriefing(actor, out); err != nil {
			return err
		}
		if actor.Role == "reviewer" {
			var id, subject, head string
			var claim int
			err := f.Store.DB.QueryRowContext(ctx, "SELECT r.id,r.review_claim,s.subject,s.head_sha FROM review_request r JOIN review_set s ON s.id=r.set_id WHERE r.reviewer=? AND r.state='assigned' AND s.state='open' ORDER BY r.rowid LIMIT 1", actor.Name).Scan(&id, &claim, &subject, &head)
			if errors.Is(err, sql.ErrNoRows) {
				fmt.Fprintln(out, "assigned: none")
			} else if err != nil {
				return err
			} else {
				fmt.Fprintf(out, "assigned: %s claim %d %s head %s\n", id, claim, subject, head)
			}
			var idea string
			if err := f.Store.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT value FROM kv WHERE key=?),'none')", "session_idea:"+actor.Name).Scan(&idea); err != nil {
				return err
			}
			fmt.Fprintln(out, "session idea:", idea)
		}
		mail, err := unreadMessages(f.Store.DB, actor.Name)
		if err != nil {
			return err
		}
		fmt.Fprint(out, mail)
		owner = actor.Name
		var stop string
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT stop_for FROM agent WHERE name=?),'')", owner).Scan(&stop); err != nil {
			return err
		}
		if stop != "" {
			fmt.Fprintln(out, "stop_for:", stop)
		}
	} else if ticket != "" {
		if err := f.ticketRecord(ctx, ticket, out); err != nil {
			return err
		}
		return f.brief(ctx, out)
	} else {
		for _, a := range f.Config.Agents {
			a, err := appliedConfig(f.Store.DB, a)
			if err != nil {
				return err
			}
			var family, desired, handle, state, stop string
			var busy bool
			err = f.Store.DB.QueryRowContext(ctx, `SELECT COALESCE(a.family,?),COALESCE(a.desired,'running'),COALESCE(a.handle,''),COALESCE(a.last_state,''),COALESCE(a.stop_for,''),EXISTS(SELECT 1 FROM ticket WHERE owner=? AND status IN ('assigned','in_progress')) FROM (SELECT 1) LEFT JOIN agent AS a ON a.name=?`, a.Family, a.Name, a.Name).Scan(&family, &desired, &handle, &state, &stop, &busy)
			if err != nil {
				return err
			}
			busy = busy || stop != ""
			fmt.Fprintf(out, "%s role=%s family=%s desired=%s busy=%t available=%t handle=%s last_state=%s stop_for=%s\n", a.Name, a.Role, family, desired, busy, a.Role == "worker" && desired == "running" && !busy, handle, state, stop)
		}
		edited, err := editedRoles(filepath.Join(filepath.Dir(f.Store.Path), "roles"))
		if err != nil {
			return err
		}
		for _, role := range edited {
			fmt.Fprintf(out, "roles/%s.md edited, behind the shipped text\n", role)
		}
	}
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT id,status,COALESCE(owner,''),claim FROM ticket WHERE (?='' OR (owner=? AND status NOT IN ('merged','cancelled'))) ORDER BY id", owner, owner)
	if err := eachRow(rows, err, func() error {
		var id, status, assigned string
		var claim int
		if err := rows.Scan(&id, &status, &assigned, &claim); err != nil {
			return err
		}
		stale, by, err := Stale(f.Store.DB, id)
		if err != nil {
			return err
		}
		if name == "whoami" {
			branch, err := f.TicketBranch(f.Store.DB, id, claim)
			if err != nil {
				return err
			}
			pending, err := setupPending(f.Store.DB, id, claim)
			if err != nil {
				return err
			}
			if pending {
				fmt.Fprintf(out, "%s claim=%d status=%s branch=%s setup=setting up stale=%t by=v%d\n", id, claim, status, branch, stale, by)
			} else {
				fmt.Fprintf(out, "%s claim=%d status=%s branch=%s worktree=%s stale=%t by=v%d\n", id, claim, status, branch, f.Worktree(id, claim), stale, by)
			}
			if actor.Role == "worker" {
				findings, err := f.Store.DB.QueryContext(ctx, `SELECT f.finding,f.severity,COALESCE(f.evidence,'')
					FROM finding f JOIN review_round r ON r.ticket=f.ticket AND r.claim=f.claim AND r.round=f.round
					WHERE r.ticket=? AND r.claim=? AND r.round=(SELECT MAX(round) FROM review_round WHERE ticket=r.ticket AND claim=r.claim)
					AND r.verdict='continue' AND f.state='open' ORDER BY f.rowid`, id, claim)
				if err := eachRow(findings, err, func() error {
					var finding, severity, evidence string
					if err := findings.Scan(&finding, &severity, &evidence); err != nil {
						return err
					}
					fmt.Fprintf(out, "  %s severity=%s evidence=%s\n", finding, severity, evidence)
					return nil
				}); err != nil {
					return err
				}
				if err := f.overruledDecisions(ctx, id, out); err != nil {
					return err
				}
			}
		} else {
			fmt.Fprintf(out, "%s status=%s owner=%s claim=%d stale=%t by=v%d\n", id, status, assigned, claim, stale, by)
		}
		return err
	}); err != nil {
		return err
	}
	if name == "whoami" {
		if err := f.brief(ctx, out); err != nil {
			return err
		}
		return f.agentBriefing(ctx, actor, out)
	}
	return nil
}

// agentBriefing gives a fresh session what it needs to continue from the
// store: the origin to clone and, for an architect, its questions and the
// state of its cut.
func (f Factory) agentBriefing(ctx context.Context, actor Actor, out io.Writer) error {
	origin := "unknown"
	if url, err := repoGit(ctx, f.Store.RepoPath, "remote", "get-url", "origin"); err == nil {
		origin = strings.TrimSpace(string(url))
	}
	fmt.Fprintln(out, "origin", origin)
	forgeName := f.Config.Forge
	if forgeName == "" {
		forgeName = "git"
	}
	fmt.Fprintln(out, "forge", forgeName)
	if actor.Role != "architect" {
		return nil
	}
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT id,state,body,COALESCE(answer,'-') FROM item WHERE created_by=? AND kind='question' ORDER BY created_at,CAST(substr(id,3) AS INTEGER)", actor.Name)
	if err := eachRow(rows, err, func() error {
		var id, state, body, answer string
		if err := rows.Scan(&id, &state, &body, &answer); err != nil {
			return err
		}
		head := []rune(strings.ReplaceAll(body, "\n", " "))
		if len(head) > 80 {
			head = head[:80]
		}
		fmt.Fprintf(out, "%s state=%s body=%s answer=%s\n", id, state, string(head), answer)
		return nil
	}); err != nil {
		return err
	}
	for _, key := range []string{"cut_pending", "restart_pending"} {
		var value string
		err := f.Store.DB.QueryRowContext(ctx, "SELECT value FROM kv WHERE key=?", key+":"+actor.Name).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s=%s\n", key, value)
	}
	return nil
}
func (f Factory) brief(ctx context.Context, out io.Writer) error {
	var version int
	var reserved string
	err := f.Store.DB.QueryRowContext(ctx, "SELECT version,reserved FROM spec ORDER BY version DESC LIMIT 1").Scan(&version, &reserved)
	if errors.Is(err, sql.ErrNoRows) {
		fmt.Fprintln(out, "spec: none")
		return nil
	}
	if err != nil {
		return err
	}
	var decisions []string
	if err := json.Unmarshal([]byte(reserved), &decisions); err != nil {
		return err
	}
	fmt.Fprintf(out, "spec v%d %s\n", version, filepath.Join(filepath.Dir(f.Store.Path), "spec", fmt.Sprintf("v%d.md", version)))
	for _, decision := range decisions {
		fmt.Fprintln(out, decision)
	}
	return nil
}
func (f Factory) ticketRecord(ctx context.Context, id string, out io.Writer) error {
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT * FROM ticket WHERE id=?", id)
	found := false
	err = eachRow(rows, err, func() error {
		columns, err := rows.Columns()
		if err != nil {
			return err
		}
		values := make([]any, len(columns))
		refs := make([]any, len(columns))
		for i := range refs {
			refs[i] = &values[i]
		}
		if err := rows.Scan(refs...); err != nil {
			return err
		}
		for i, name := range columns {
			if values[i] == nil {
				values[i] = ""
			}
			fmt.Fprintf(out, "%s: %v\n", name, values[i])
		}
		found = true
		return nil
	})
	if err != nil || found {
		return err
	}
	return store.NotFound{What: id}
}
