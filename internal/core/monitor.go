package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func (f Factory) passStep(ctx context.Context, name string, fn func(*store.Tx) (string, error)) error {
	req := store.Request{Actor: "pass", Command: "pass " + name}
	result, err := f.Store.Write(ctx, req, fn)
	if err == nil {
		f.AfterCommit(ctx, req, result.Effects)
	}
	return err
}
func (f Factory) passPushes(ctx context.Context) error {
	type claim struct {
		id, head string
		n        int
	}
	var claims []claim
	rows, err := f.Store.DB.QueryContext(ctx, `SELECT t.id,t.claim,COALESCE(a.last_push_sha,'') FROM ticket t JOIN assignment a ON a.ticket=t.id AND a.claim=t.claim WHERE t.status='in_progress' ORDER BY t.rowid`)
	if err := eachRow(rows, err, func() error {
		var c claim
		err := rows.Scan(&c.id, &c.n, &c.head)
		claims = append(claims, c)
		return err
	}); err != nil {
		return err
	}
	for _, c := range claims {
		branch, err := f.TicketBranch(f.Store.DB, c.id, c.n)
		if err != nil {
			return err
		}
		out, err := repoGit(ctx, f.Store.RepoPath, "ls-remote", "origin", "refs/heads/"+branch)
		if err != nil {
			if err := f.passFailure(ctx, "push head "+c.id, err); err != nil {
				return err
			}
			continue
		}
		fields := strings.Fields(string(out))
		if len(fields) == 0 || fields[0] == c.head {
			continue
		}
		head := fields[0]
		if err := f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass pushes", Ticket: c.id, Claim: c.n}, func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE assignment SET last_push_sha=?,last_push_at=? WHERE ticket=? AND claim=? AND EXISTS(SELECT 1 FROM ticket WHERE id=? AND claim=? AND status='in_progress')`, head, tx.At(), c.id, c.n, c.id, c.n)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}
func (f Factory) passMessages(ctx context.Context) error {
	return f.passStep(ctx, "messages", func(tx *store.Tx) (string, error) {
		rows, err := tx.Query(`SELECT m.id,m.sender,m.recipient FROM message m WHERE m.expect_by<? AND m.reminded_at IS NULL AND NOT EXISTS(SELECT 1 FROM message reply WHERE reply.reply_to=m.id) ORDER BY m.rowid`, tx.At())
		err = eachRow(rows, err, func() error {
			var id, sender, recipient string
			if err := rows.Scan(&id, &sender, &recipient); err != nil {
				return err
			}
			if err := tx.Outbox(sender, fmt.Sprintf("no answer from %s (%s)", recipient, id), "", ""); err != nil {
				return err
			}
			if err := tx.Outbox(recipient, fmt.Sprintf("%s is waiting on %s", sender, id), "", ""); err != nil {
				return err
			}
			_, err := tx.Exec("UPDATE message SET reminded_at=? WHERE id=?", tx.At(), id)
			return err
		})
		return "applied", err
	})
}
func (f Factory) dispatcher(q SpecReader) (string, error) {
	for _, a := range f.Config.Agents {
		a, err := appliedConfig(q, a)
		if err != nil {
			return "", err
		}
		if a.Role == "dispatcher" {
			return a.Name, nil
		}
	}
	return "", nil
}
func (f Factory) passDispatcher(ctx context.Context) error {
	dispatcher, err := f.dispatcher(f.Store.DB)
	if err != nil {
		return err
	}
	if dispatcher == "" {
		return nil
	}
	return f.passStep(ctx, "dispatcher", func(tx *store.Tx) (string, error) {
		if _, err := tx.Exec("UPDATE item SET seen_at=? WHERE kind IN ('scheduler','decision','added','tickets') AND state='open' AND seen_at IS NULL", tx.At()); err != nil {
			return "", err
		}
		rows, err := tx.Query("SELECT id FROM item WHERE state='open' AND seen_at IS NULL ORDER BY rowid")
		var ids []string
		if err := eachRow(rows, err, func() error { var id string; err := rows.Scan(&id); ids = append(ids, id); return err }); err != nil {
			return "", err
		}
		if len(ids) == 0 {
			return "no-op", nil
		}
		if err := tx.Outbox(dispatcher, "new: "+strings.Join(ids, ", ")+"; run jax needs-you", "", ""); err != nil {
			return "", err
		}
		_, err = tx.Exec("UPDATE item SET seen_at=? WHERE state='open' AND seen_at IS NULL", tx.At())
		return "applied", err
	})
}
func (f Factory) passExportPush(ctx context.Context) error {
	if f.Config.ExportRemote == "" {
		return nil
	}
	now, err := f.Store.Clock.Now()
	if err != nil {
		return err
	}
	var last string
	err = f.Store.DB.QueryRowContext(ctx, "SELECT value FROM kv WHERE key='last_push_at'").Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if last != "" {
		at, err := time.Parse(time.RFC3339, last)
		if err != nil {
			return err
		}
		if now.Sub(at) < 10*time.Minute {
			return nil
		}
	}
	_, err = gitOutput(ctx, filepath.Join(filepath.Dir(f.Store.Path), "export"), "", nil, "push", "--", f.Config.ExportRemote, "HEAD:main")
	if err != nil {
		return f.passFailure(ctx, "export push", err)
	}
	return f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "export push"}, func(tx *store.Tx) error { return setKV(tx, "last_push_at", tx.At()) })
}
func setKV(tx *store.Tx, key, value string) error {
	_, err := tx.Exec("INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
	return err
}
