package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/stilloo/jax/contract"
	backend "github.com/stilloo/jax/internal/runtime"
	"github.com/stilloo/jax/internal/store"
)

var secrets = []*regexp.Regexp{
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{8,}`), regexp.MustCompile(`(?:github_pat_[A-Za-z0-9_]{20,}|gh[pousr]_[A-Za-z0-9]{20,})`), regexp.MustCompile(`AKIA[0-9A-Z]{16}`), regexp.MustCompile(`xox[abprs]-[A-Za-z0-9-]+`), regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
}
var privateBegin = regexp.MustCompile(`-----BEGIN ([A-Z ]*PRIVATE KEY)-----`)
var basicAuth = regexp.MustCompile(`(?i)(Authorization:\s*Basic\s+)[A-Za-z0-9+/=]+`)
var urlPassword = regexp.MustCompile(`(https?://[^\s/:@]+:)[^\s@]+(@)`)
var secretValue = regexp.MustCompile(`(?i)(\b(?:[a-z0-9]+_)*(?:api[_-]?key|token|secret(?:_access_key)?|password)["']?\s*(?:=>|[:=])\s*)["']?[^\s"',}]+["']?`)

func redact(text string) string {
	for {
		match := privateBegin.FindStringSubmatchIndex(text)
		if match == nil {
			break
		}
		end := "-----END " + text[match[2]:match[3]] + "-----"
		tail := strings.Index(text[match[1]:], end)
		through := len(text)
		if tail >= 0 {
			through = match[1] + tail + len(end)
		}
		text = text[:match[0]] + "[redacted]" + text[through:]
	}
	for _, pattern := range secrets {
		text = pattern.ReplaceAllString(text, "[redacted]")
	}
	text = basicAuth.ReplaceAllString(text, "${1}[redacted]")
	text = urlPassword.ReplaceAllString(text, "${1}[redacted]${2}")
	return secretValue.ReplaceAllString(text, "${1}[redacted]")
}
func (f Factory) Peek(ctx context.Context, actor Actor, name string, lines int, out io.Writer) error {
	if err := f.Permission(f.Store.DB, actor, "peek", PermissionArgs{}); err != nil {
		return err
	}
	if _, ok := f.Config.Agent(name); !ok {
		return store.NotFound{What: name}
	}
	var handle sql.NullString
	if err := f.Store.DB.QueryRowContext(ctx, "SELECT handle FROM agent WHERE name=?", name).Scan(&handle); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !handle.Valid || handle.String == "" {
		return store.NotFound{What: "live handle for " + name}
	}
	if lines <= 0 {
		return store.Rejected{Reason: "lines must be positive"}
	}
	var capture contract.CaptureResp
	if err := backend.Call(ctx, f.Config.Runtime, "capture", contract.CaptureReq{Handle: handle.String, Lines: lines}, &capture); err != nil {
		return err
	}
	_, err := io.WriteString(out, redact(capture.Text))
	return err
}

type SendArgs struct {
	Expect, ReplyTo, Ticket string
	Urgent                  bool
}

func (f Factory) Send(tx *store.Tx, actor Actor, recipient, text string, args SendArgs) (string, error) {
	if err := f.Permission(tx, actor, "send", PermissionArgs{}); err != nil {
		return "", err
	}
	if strings.HasPrefix(recipient, "human/") || recipient == "human" {
		return "", store.Rejected{Reason: "use req needs-user"}
	}
	if _, ok := f.Config.Agent(recipient); !ok {
		return "", store.NotFound{What: recipient}
	}
	var id, ticket string
	var urgent bool
	err := tx.QueryRow("SELECT id,urgent,COALESCE(ticket,'') FROM message WHERE sender=? AND recipient=? AND body=? AND COALESCE(reply_to,'')=? AND read_at IS NULL ORDER BY rowid LIMIT 1", actor.Name, recipient, text, args.ReplyTo).Scan(&id, &urgent, &ticket)
	if err == nil {
		if !urgent && args.Urgent {
			if _, err := tx.Exec("UPDATE message SET urgent=1 WHERE id=?", id); err != nil {
				return "", err
			}
			return id, tx.Outbox(recipient, "urgent "+id+" from "+actor.Name+"; run jax inbox", "", ticket)
		}
		return "no-op", nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var expect any
	if args.Expect != "" {
		d, err := time.ParseDuration(args.Expect)
		if err != nil || d <= 0 {
			return "", store.Rejected{Reason: "expect must be a positive duration"}
		}
		expect = parsed(tx.At()).Add(d).Format(time.RFC3339)
	}
	if args.Ticket != "" {
		if _, err := ReadTicket(tx, args.Ticket); err != nil {
			return "", err
		}
	}
	if args.ReplyTo != "" {
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM message WHERE id=? AND sender=? AND recipient=?", args.ReplyTo, recipient, actor.Name).Scan(&count); err != nil {
			return "", err
		}
		if count == 0 {
			return "", store.Rejected{Reason: "reply-to must name a message from the recipient to you"}
		}
	}
	id, err = newMessage(tx, actor.Name, recipient, args.Ticket, text, args.ReplyTo, expect, args.Urgent)
	if err != nil {
		return "", err
	}
	if args.ReplyTo != "" {
		if _, err := tx.Exec("UPDATE message SET expect_by=NULL WHERE id=?", args.ReplyTo); err != nil {
			return "", err
		}
	}
	return id, nil
}

func newMessage(tx *store.Tx, sender, recipient, ticket, body, replyTo string, expect any, urgent bool) (string, error) {
	var id string
	if err := tx.QueryRow("INSERT INTO message(id,at,sender,recipient,ticket,body,reply_to,expect_by,urgent) SELECT 'M-'||(COALESCE(MAX(CAST(substr(id,3) AS INTEGER)),0)+1),?,?,?,NULLIF(?,''),?,NULLIF(?,''),?,? FROM message RETURNING id", tx.At(), sender, recipient, ticket, body, replyTo, expect, urgent).Scan(&id); err != nil {
		return "", err
	}
	bell := id + " from " + sender + "; run jax inbox"
	if urgent {
		bell = "urgent " + bell
	}
	return id, tx.Outbox(recipient, bell, "", ticket)
}

// InboxAll prints every message to the actor, read or not, and marks
// nothing, so a session that died before recording a message can recover it.
func (f Factory) InboxAll(tx *store.Tx, actor Actor) (string, error) {
	if err := f.Permission(tx, actor, "inbox", PermissionArgs{}); err != nil {
		return "", err
	}
	return messages(tx, actor.Name, true)
}
func (f Factory) Inbox(tx *store.Tx, actor Actor) (string, error) {
	if err := f.Permission(tx, actor, "inbox", PermissionArgs{}); err != nil {
		return "", err
	}
	text, err := unreadMessages(tx, actor.Name)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec("UPDATE message SET read_at=? WHERE recipient=? AND read_at IS NULL", tx.At(), actor.Name)
	return text, err
}
func unreadMessages(q workingReader, recipient string) (string, error) {
	return messages(q, recipient, false)
}
func messages(q workingReader, recipient string, all bool) (string, error) {
	var text strings.Builder
	order := "urgent DESC,rowid"
	if all {
		order = "rowid"
	}
	rows, err := q.Query("SELECT id,sender,body,COALESCE(reply_to,''),COALESCE(ticket,''),COALESCE(expect_by,''),urgent FROM message WHERE recipient=? AND (? OR read_at IS NULL) ORDER BY "+order, recipient, all)
	if err := eachRow(rows, err, func() error {
		var id, sender, body, reply, ticket, expect string
		var urgent bool
		if err := rows.Scan(&id, &sender, &body, &reply, &ticket, &expect, &urgent); err != nil {
			return err
		}
		fmt.Fprintf(&text, "%s from %s", id, sender)
		if reply != "" {
			fmt.Fprintf(&text, " [re %s]", reply)
		}
		if ticket != "" {
			fmt.Fprintf(&text, " [%s]", ticket)
		}
		if expect != "" {
			fmt.Fprintf(&text, " [expect by %s]", expect)
		}

		if urgent {
			text.WriteString(" [urgent]")
		}
		fmt.Fprintf(&text, "\n%s\n\n", body)
		return nil
	}); err != nil {
		return "", err
	}
	return text.String(), nil
}
