package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func (f Factory) Export(ctx context.Context) error {
	s := f.Store
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tables []string
	rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err := eachRow(rows, err, func() error {
		tables = append(tables, "")
		return rows.Scan(&tables[len(tables)-1])
	}); err != nil {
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
		var columns, names []string
		rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_info(?) ORDER BY cid", table)
		if err := eachRow(rows, err, func() error {
			columns = append(columns, "")
			err := rows.Scan(&columns[len(columns)-1])
			names = append(names, quote(columns[len(columns)-1]))
			return err
		}); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, "SELECT "+strings.Join(names, ",")+" FROM "+quote(table)+" ORDER BY rowid")
		if err := eachRow(rows, err, func() error {
			values := make([]any, len(columns))
			refs := make([]any, len(columns))
			for i := range refs {
				refs[i] = &values[i]
			}
			if err := rows.Scan(refs...); err != nil {
				return err
			}
			row := map[string]any{}
			for i, c := range columns {
				row[c] = values[i]
			}
			data[table] = append(data[table], row)
			return encoder.Encode(struct {
				Table string         `json:"table"`
				Row   map[string]any `json:"row"`
			}{table, row})
		}); err != nil {
			return err
		}
	}
	digest, err := needsYou(ctx, tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := snapshot.Close(); err != nil {
		return err
	}
	render := func(title string, records any) []byte {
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
	if err := os.WriteFile(filepath.Join(root, "needs-you.md"), render("Needs-you", digest), 0600); err != nil {
		return err
	}
	taste := data["taste"]
	if taste == nil {
		taste = []map[string]any{}
	}
	sort.SliceStable(taste, func(i, j int) bool { return taste[i]["rule"] != nil && taste[j]["rule"] == nil })
	tasteText := render("Taste", taste)
	var struck []string
	for _, row := range data["log"] {
		if row["kind"] == "taste" && row["result"] == "struck" {
			struck = append(struck, fmt.Sprint(row["detail"]))
		}
	}
	if len(struck) > 0 {
		tasteText = append(tasteText, []byte("\n## Struck\n\n"+strings.Join(struck, "\n")+"\n")...)
	}
	if err := os.WriteFile(filepath.Join(root, "taste.md"), tasteText, 0600); err != nil {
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
	env := append(os.Environ(), "GIT_COMMITTER_NAME=jax", "GIT_COMMITTER_EMAIL=jax@localhost")
	git := func(args ...string) ([]byte, error) { return gitOutput(ctx, root, "", env, args...) }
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
