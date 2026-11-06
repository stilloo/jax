package export

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func Render(ctx context.Context, s *store.Store) error {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	root := filepath.Join(filepath.Dir(s.Path), "export")
	for _, dir := range []string{"tickets", "spec"} {
		if err := os.RemoveAll(filepath.Join(root, dir)); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			return err
		}
	}
	snapshot, err := os.Create(filepath.Join(root, "snapshot.jsonl"))
	if err != nil {
		return err
	}
	defer snapshot.Close()
	encoder := json.NewEncoder(snapshot)
	data := map[string][]map[string]any{}
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	for _, table := range tables {
		rows, err := tx.QueryContext(ctx, "PRAGMA table_info("+quote(table)+")")
		if err != nil {
			return err
		}
		var columns []string
		for rows.Next() {
			var cid, notnull, pk int
			var name, typ string
			var def any
			if err := rows.Scan(&cid, &name, &typ, &notnull, &def, &pk); err != nil {
				rows.Close()
				return err
			}
			columns = append(columns, name)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		names := make([]string, len(columns))
		for i, c := range columns {
			names[i] = quote(c)
		}
		rows, err = tx.QueryContext(ctx, "SELECT "+strings.Join(names, ",")+" FROM "+quote(table)+" ORDER BY rowid")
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
				rows.Close()
				return err
			}
			row := map[string]any{}
			for i, c := range columns {
				row[c] = values[i]
			}
			data[table] = append(data[table], row)
			if err := encoder.Encode(struct {
				Table string         `json:"table"`
				Row   map[string]any `json:"row"`
			}{table, row}); err != nil {
				rows.Close()
				return err
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := snapshot.Close(); err != nil {
		return err
	}
	render := func(title string, records []map[string]any) []byte {
		b, _ := json.MarshalIndent(records, "", "  ")
		return []byte("# " + title + "\n\n```json\n" + string(b) + "\n```\n")
	}
	for _, ticket := range data["ticket"] {
		records := []map[string]any{ticket}
		for _, table := range []string{"item", "review_round"} {
			for _, row := range data[table] {
				if row["ticket"] == ticket["id"] && (table != "item" || row["state"] != "open") {
					records = append(records, row)
				}
			}
		}
		if err := os.WriteFile(filepath.Join(root, "tickets", fmt.Sprint(ticket["id"])+".md"), render(fmt.Sprint(ticket["id"]), records), 0600); err != nil {
			return err
		}
	}
	open := []map[string]any{}
	for _, row := range data["item"] {
		if row["state"] == "open" {
			open = append(open, row)
		}
	}
	sort.SliceStable(open, func(i, j int) bool {
		a, b := open[i], open[j]
		if a["urgent"] != b["urgent"] {
			return a["urgent"].(int64) > b["urgent"].(int64)
		}
		if a["created_at"] != b["created_at"] {
			return a["created_at"].(string) < b["created_at"].(string)
		}
		x, _ := strconv.Atoi(strings.TrimPrefix(a["id"].(string), "N-"))
		y, _ := strconv.Atoi(strings.TrimPrefix(b["id"].(string), "N-"))
		return x < y
	})
	digest := render("Needs-you", open)
	for _, ticket := range data["ticket"] {
		if ticket["status"] != "done" {
			continue
		}
		var latest map[string]any
		for _, row := range data["log"] {
			if row["kind"] != "gate" || row["ticket"] != ticket["id"] {
				continue
			}
			var gate struct {
				PR   int
				Head string
			}
			if json.Unmarshal([]byte(row["detail"].(string)), &gate) == nil && fmt.Sprint(gate.PR) == fmt.Sprint(ticket["done_pr"]) {
				latest = row
			}
		}
		if latest != nil && latest["result"] == "pass" {
			var gate struct{ Head string }
			json.Unmarshal([]byte(latest["detail"].(string)), &gate)
			if gate.Head == ticket["done_head_sha"] {
				digest = append(digest, []byte(fmt.Sprintf("\nReady to merge: %s PR #%v %s\n", ticket["id"], ticket["done_pr"], gate.Head))...)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(root, "needs-you.md"), digest, 0600); err != nil {
		return err
	}
	taste := data["taste"]
	if taste == nil {
		taste = []map[string]any{}
	}
	sort.SliceStable(taste, func(i, j int) bool { return taste[i]["rule"] != nil && taste[j]["rule"] == nil })
	if err := os.WriteFile(filepath.Join(root, "taste.md"), render("Taste", taste), 0600); err != nil {
		return err
	}
	for _, spec := range data["spec"] {
		name := fmt.Sprintf("v%v.md", spec["version"])
		b, err := os.ReadFile(filepath.Join(filepath.Dir(s.Path), "spec", name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(root, "spec", name), b, 0600); err != nil {
			return err
		}
	}
	git := func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_COMMITTER_NAME=jax", "GIT_COMMITTER_EMAIL=jax@localhost")
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return out, fmt.Errorf("export git: %w: %s", err, out)
		}
		return out, nil
	}
	if err := os.Remove(filepath.Join(root, ".git", "index.lock")); err != nil && !os.IsNotExist(err) {
		return err
	}
	if _, err := git("init", "-q"); err != nil {
		return err
	}
	if _, err := git("add", "-A"); err != nil {
		return err
	}
	if out, err := git("status", "--porcelain"); err != nil {
		return err
	} else if len(out) == 0 {
		return nil
	}
	_, err = git("-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "commit", "-q", "--author", "jax <jax@localhost>", "-m", "Export factory state")
	return err
}
