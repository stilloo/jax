package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strconv"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) digest(ctx context.Context, actor Actor, asJSON bool, out io.Writer) error {
	tx, err := f.Store.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n, err := needsYou(ctx, tx)
	if err != nil {
		return err
	}
	var boundary int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM log").Scan(&boundary); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var text bytes.Buffer
	if asJSON {
		if err := json.NewEncoder(&text).Encode(n); err != nil {
			return err
		}
	} else {
		for _, item := range n.Items {
			if item.Kind == "decision" {
				continue
			}
			urgent := ""
			if item.Urgent {
				urgent = " [urgent]"
			}
			subject := item.Ticket
			if subject == "" {
				subject = "(" + item.CreatedBy + ")"
			}
			fmt.Fprintf(&text, "%s %s %s%s\n%s\n\n", item.ID, item.Kind, subject, urgent, item.Body)
		}
		decisions := false
		for _, item := range n.Items {
			if item.Kind != "decision" {
				continue
			}
			if !decisions {
				fmt.Fprintln(&text, "Decisions (for your information):")
				decisions = true
			}
			fmt.Fprintf(&text, "%s %s by %s\n%s\n\n", item.ID, item.Ticket, item.CreatedBy, item.Body)
		}
		if len(n.Ready) > 0 {
			fmt.Fprintln(&text, "Ready to merge:")
		}
		for _, ref := range n.Ready {
			fmt.Fprintf(&text, "%s %s %s\n", ref.Ticket, ref.Ref, ref.Head)
		}
		if len(n.OrgChanges) > 0 {
			fmt.Fprintln(&text, "Config changes:")
		}
		for _, change := range n.OrgChanges {
			fmt.Fprintln(&text, string(change))
		}
	}
	if _, err := io.Copy(out, &text); err != nil {
		return err
	}
	if actor.Role != "human" {
		return nil
	}
	return f.Store.Bookkeep(ctx, store.Request{Actor: "digest", Command: "needs-you"}, func(tx *store.Tx) error {
		if err := setKV(tx, "last_digest", tx.At()); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO kv(key,value) VALUES('last_digest_log_id',?) ON CONFLICT(key) DO UPDATE SET value=CAST(MAX(CAST(value AS INTEGER),CAST(excluded.value AS INTEGER)) AS TEXT)", strconv.FormatInt(boundary, 10))
		return err
	})
}
