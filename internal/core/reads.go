package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) Read(ctx context.Context, actor Actor, name, ticket string, asJSON bool, out io.Writer) error {
	if name == "needs-you" {
		n, err := f.NeedsYou(ctx)
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(out).Encode(n)
		}
		for _, item := range n.Items {
			urgent := ""
			if item.Urgent {
				urgent = " [urgent]"
			}
			fmt.Fprintf(out, "%s %s %s%s\n%s\n\n", item.ID, item.Kind, item.Ticket, urgent, item.Body)
		}
		if len(n.ReadyPRs) > 0 {
			fmt.Fprintln(out, "Ready to merge:")
		}
		for _, pr := range n.ReadyPRs {
			fmt.Fprintf(out, "%s PR #%d %s\n", pr.Ticket, pr.PR, pr.Head)
		}
		return nil
	}
	owner := ""
	if name == "whoami" {
		fmt.Fprintln(out, actor.Name)
		if actor.Role == "human" {
			return f.brief(ctx, out)
		}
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
			var family, desired, handle, state, stop string
			var busy bool
			err := f.Store.DB.QueryRowContext(ctx, `SELECT COALESCE(a.family,?),COALESCE(a.desired,'running'),COALESCE(a.handle,''),COALESCE(a.last_state,''),COALESCE(a.stop_for,''),EXISTS(SELECT 1 FROM ticket WHERE owner=? AND status IN ('assigned','in_progress')) FROM (SELECT 1) LEFT JOIN agent AS a ON a.name=?`, a.Family, a.Name, a.Name).Scan(&family, &desired, &handle, &state, &stop, &busy)
			if err != nil {
				return err
			}
			busy = busy || stop != ""
			fmt.Fprintf(out, "%s role=%s family=%s desired=%s busy=%t available=%t handle=%s last_state=%s stop_for=%s\n", a.Name, a.Role, family, desired, busy, a.Role == "worker" && desired == "running" && !busy, handle, state, stop)
		}
	}
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT id,status,COALESCE(owner,''),claim FROM ticket WHERE (?='' OR (owner=? AND status NOT IN ('merged','cancelled'))) ORDER BY id", owner, owner)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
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
			fmt.Fprintf(out, "%s claim=%d status=%s worktree=%s stale=%t by=v%d\n", id, claim, status, f.Worktree(id, claim), stale, by)
		} else {
			fmt.Fprintf(out, "%s status=%s owner=%s claim=%d stale=%t by=v%d\n", id, status, assigned, claim, stale, by)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if name == "whoami" {
		return f.brief(ctx, out)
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
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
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
		return nil
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return store.NotFound{What: id}
}
