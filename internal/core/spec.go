package core

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

type Spec struct{ GitDir, Dir string }
type SpecReader interface{ QueryRow(string, ...any) *sql.Row }

var requirementLine = regexp.MustCompile(`(?m)^\[S-[0-9]+\]`)
var reservedLine = regexp.MustCompile(`(?m)^\[R-[0-9]+\][^\n]*`)

func currentSpec(q SpecReader) (version int, text string, err error) {
	err = q.QueryRow("SELECT version,text FROM spec ORDER BY version DESC LIMIT 1").Scan(&version, &text)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}
func Epoch(q SpecReader) (int, error) {
	var version int
	err := q.QueryRow(`SELECT COALESCE(MAX(version),0) FROM spec WHERE affects='["*"]'`).Scan(&version)
	return version, err
}

// Stale identifies the earliest unread version affecting this ticket.
func Stale(q SpecReader, ticket string) (bool, int, error) {
	var by sql.NullInt64
	err := q.QueryRow("SELECT MIN(s.version) FROM ticket AS t LEFT JOIN spec AS s ON s.version>t.spec_read AND EXISTS(SELECT 1 FROM json_each(s.affects) WHERE value IN (t.id, '*')) WHERE t.id=? GROUP BY t.id", ticket).Scan(&by)
	if errors.Is(err, sql.ErrNoRows) {
		err = store.NotFound{What: ticket}
	}
	return by.Valid, int(by.Int64), err
}

// FreezeArgs carries what the freeze rule needs beyond the text: the frozen
// file's path and the home of every configured architect, because a spec
// written in an architect's home hands that architect the ticket cut.
type FreezeArgs struct {
	TicketsPath string
	Path        string
	Architects  map[string]string
	ReadTickets func() ([]byte, error)
	Cut         func(*store.Tx, []byte) (string, error)
}

func (s Spec) Freeze(tx *store.Tx, text string, args FreezeArgs) (string, error) {
	version, current, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	if version > 0 && text == current {
		if args.TicketsPath != "" {
			return "", store.Rejected{Reason: "spec is already frozen; add its tickets with jax ticket add"}
		}
		return "no-op", nil
	}
	if !requirementLine.MatchString(text) {
		return "", store.Rejected{Reason: "spec has no [S-n] lines"}
	}
	var live int
	if err := tx.QueryRow("SELECT count(*) FROM ticket WHERE status NOT IN ('merged','cancelled')").Scan(&live); err != nil {
		return "", err
	}
	if live > 0 {
		return "", store.Rejected{Reason: "live tickets prevent refreeze"}
	}
	// A pending cut holds the epoch until that design's tickets exist.
	var key, pending string
	err = tx.QueryRow("SELECT key,value FROM kv WHERE key LIKE 'cut_pending:%' ORDER BY key LIMIT 1").Scan(&key, &pending)
	if err == nil {
		return "", store.Rejected{Reason: fmt.Sprintf("tickets of %s not yet cut by %s", pending, strings.TrimPrefix(key, "cut_pending:"))}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	version++
	// Ticket validation reads the new spec in this transaction. Publish its
	// file only after validation succeeds, so a rejected cut leaves no file.
	if err := s.insert(tx, version, text, []string{"*"}); err != nil {
		return "", err
	}
	if args.TicketsPath != "" {
		tickets, err := os.ReadFile(args.TicketsPath)
		if err != nil {
			return "", err
		}
		if _, err := args.Cut(tx, tickets); err != nil {
			return "", err
		}
	}
	slug := filepath.Base(filepath.Dir(args.Path))
	if args.Path != "" {
		parts := strings.Split(filepath.ToSlash(filepath.Clean(args.Path)), "/")
		for i := 0; i+3 < len(parts); i++ {
			if parts[i] == "docs" && parts[i+1] == "design" {
				slug = parts[i+2]
			}
		}
		if _, err := tx.Exec("UPDATE review_set SET state='recorded' WHERE subject=? AND state='complete'", "spec:"+slug); err != nil {
			return "", err
		}
		if err := cancelSubjectSets(tx, "subject", "spec:"+slug, "spec frozen"); err != nil {
			return "", err
		}
	}
	if args.Path == "" {
		return "applied", s.publish(version, text)
	}
	if err := setKV(tx, fmt.Sprintf("spec_slug:v%d", version), slug); err != nil {
		return "", err
	}
	for name, home := range args.Architects {
		if store.RelativeWithin(home, args.Path) == "" {
			continue
		}
		var tickets []byte
		if args.ReadTickets != nil && args.TicketsPath == "" {
			var err error
			tickets, err = args.ReadTickets()
			if err != nil {
				return "", err
			}
		}
		frozen := fmt.Sprintf("v%d", version)
		doorbell := "spec " + frozen + " frozen; cut tickets"
		if tickets != nil || args.TicketsPath != "" {
			if args.TicketsPath == "" {
				if _, err := args.Cut(tx, tickets); err != nil {
					var rejected store.Rejected
					if errors.As(err, &rejected) {
						return "", store.Rejected{Reason: "tickets.toml: " + rejected.Reason}
					}
					return "", err
				}
			}
			var ids []string
			rows, err := tx.Query("SELECT id FROM ticket WHERE epoch=? ORDER BY rowid", version)
			if err := eachRow(rows, err, func() error {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				ids = append(ids, id)
				return nil
			}); err != nil {
				return "", err
			}
			if err := setKV(tx, "restart_pending:"+name, "cut"); err != nil {
				return "", err
			}
			if len(ids) > 2 {
				ids = []string{ids[0], ids[len(ids)-1]}
			}
			doorbell = "spec " + frozen + " frozen; tickets " + strings.Join(ids, "..") + " cut"
		} else if err := setKV(tx, "cut_pending:"+name, frozen); err != nil {
			return "", err
		}
		if _, err := tx.Exec("UPDATE item SET state='answered',answer=?,answered_by=?,answered_at=?,answer_source='' WHERE created_by=? AND kind='question' AND ticket IS NULL AND state='open'", "frozen as "+frozen, tx.Actor(), tx.At(), name); err != nil {
			return "", err
		}
		if err := tx.Outbox(name, doorbell, "", ""); err != nil {
			return "", err
		}
	}
	return "applied", s.publish(version, text)
}

type ProposalArgs struct {
	Reopens []string
	Clarify bool
}

func (s Spec) Propose(tx *store.Tx, why string, tickets []string, patch string, args ProposalArgs) (string, error) {
	if strings.Contains(why, "\n\n") {
		return "", store.Rejected{Reason: "proposal why must not contain a blank line"}
	}
	tickets = uniqueStrings(tickets)
	if len(tickets) == 0 || len(tickets) == 1 && tickets[0] == "" {
		return "", store.Rejected{Reason: "proposal must name at least one ticket"}
	}
	body := why + "\n\ntickets: " + strings.Join(tickets, ",")
	if len(args.Reopens) > 0 {
		body += "\nreopens: " + strings.Join(args.Reopens, ",")
	}
	if args.Clarify {
		body += "\nclarify: true"
	}
	body += "\n\n" + patch
	var id string
	err := tx.QueryRow("SELECT id FROM item WHERE kind='proposal' AND state='open' AND body=?", body).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	version, text, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	if version == 0 {
		return "", store.NotFound{What: "spec"}
	}
	for _, ticket := range tickets {
		if t, err := ReadTicket(tx, ticket); err != nil {
			return "", err
		} else if t.Status == "merged" || t.Status == "cancelled" {
			return "", store.Rejected{Reason: ticket + " is " + t.Status}
		}
	}
	for _, id := range args.Reopens {
		if err := reopenable(tx, id); err != nil {
			return "", err
		}
	}
	if _, err := applySpecPatch(tx.Context(), text, patch); err != nil {
		return "", err
	}
	return addItem(tx, "proposal", "", body, false)
}

type proposal struct {
	Why, Patch string
	Tickets    []string
	ProposalArgs
}

func proposalBody(body string) (p proposal, err error) {
	why, rest, ok := strings.Cut(body, "\n\ntickets: ")
	metadata, patch, complete := strings.Cut(rest, "\n\n")
	if !ok || !complete {
		return p, store.Rejected{Reason: "invalid proposal body"}
	}
	lines := strings.Split(metadata, "\n")
	p.Why, p.Patch, p.Tickets = why, patch, strings.Split(lines[0], ",")
	for _, line := range lines[1:] {
		if ids, ok := strings.CutPrefix(line, "reopens: "); ok {
			p.Reopens = strings.Split(ids, ",")
		}
		if line == "clarify: true" {
			p.Clarify = true
		}
	}
	return p, nil
}

func openProposal(tx *store.Tx, id string) (proposal, error) {
	var kind, state, body string
	if err := tx.QueryRow("SELECT kind,state,body FROM item WHERE id=?", id).Scan(&kind, &state, &body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = store.NotFound{What: id}
		}
		return proposal{}, err
	}
	if kind != "proposal" || state != "open" {
		return proposal{}, store.Rejected{Reason: id + " is not an open proposal"}
	}
	return proposalBody(body)
}
func reopenable(tx *store.Tx, id string) error {
	var valid bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM item WHERE id=? AND state='answered' AND kind IN('question','blocked','stalled'))", id).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return store.Rejected{Reason: id + " is not an answered decision"}
	}
	return nil
}
func (s Spec) Accept(tx *store.Tx, id string, actors ...Actor) (string, error) {
	p, err := openProposal(tx, id)
	if err != nil {
		return "", err
	}
	actor := Actor{tx.Actor(), "human"}
	if len(actors) > 0 {
		actor = actors[0]
	}
	if ok, _ := Allowed(actor, "spec accept", PermissionArgs{Clarification: p.Clarify}); !ok {
		return "", store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	for _, id := range p.Reopens {
		if err := reopenable(tx, id); err != nil {
			return "", err
		}
	}
	version, text, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	text, err = applySpecPatch(tx.Context(), text, p.Patch)
	if err != nil {
		return "", err
	}
	if err := s.invalidate(tx, version+1, p.Tickets); err != nil {
		return "", err
	}
	for _, id := range p.Reopens {
		var ticket string
		if err := tx.QueryRow("SELECT COALESCE(ticket,'') FROM item WHERE id=?", id).Scan(&ticket); err != nil {
			return "", err
		}
		if _, err := tx.Exec("UPDATE item SET state='open',seen_at=NULL,pushed_at=NULL WHERE id=?", id); err != nil {
			return "", err
		}
		if ticket != "" {
			t, err := ReadTicket(tx, ticket)
			if err != nil {
				return "", err
			}
			if t.Status == "assigned" || t.Status == "in_progress" || t.Status == "done" || t.Status == "blocked" {
				if err := cancelTicketSets(tx, ticket, "decision reopened"); err != nil {
					return "", err
				}
				if err := tx.CAS(ticket, t.Rev, "status='needs_user',updated_at=?", tx.At()); err != nil {
					return "", err
				}
				if t.Owner != "" {
					if err := tx.Outbox(t.Owner, ticket+" waiting on "+id+", stop that thread", "", ""); err != nil {
						return "", err
					}
				}
			}
		}
	}
	if p.Clarify {
		clarified, err := addItem(tx, "clarified", "", p.Why, false)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec("UPDATE item SET spec_version=? WHERE id=?", version+1, clarified); err != nil {
			return "", err
		}
		if _, err := event(tx, tx.Actor(), "clarification", "", 0, map[string]string{"item": clarified, "proposal": id}); err != nil {
			return "", err
		}
	}

	if _, err := tx.Exec("UPDATE item SET state='accepted',answered_by=?,answered_at=? WHERE id=?", tx.Actor(), tx.At(), id); err != nil {
		return "", err
	}
	if err := tx.Taste(id, p.Why, "accepted", p.Why); err != nil {
		return "", err
	}
	if err := s.insert(tx, version+1, text, p.Tickets); err != nil {
		return "", err
	}
	return "applied", s.publish(version+1, text)
}
func (s Spec) invalidate(tx *store.Tx, version int, tickets []string) error {
	for _, ticket := range tickets {
		t, err := ReadTicket(tx, ticket)
		if err != nil {
			return err
		}
		if t.Status == "merged" || t.Status == "cancelled" {
			continue
		}
		if status := map[string]string{"done": "assigned", "needs_user": "needs_user", "blocked": "blocked"}[t.Status]; status != "" {
			if err := cancelTicketSets(tx, ticket, "spec invalidated"); err != nil {
				return err
			}
			if err := tx.CAS(ticket, t.Rev, "status=?, done_pr=NULL, done_ref=NULL, done_head_sha=NULL, done_spec_version=NULL, done_family=NULL, updated_at=?", status, tx.At()); err != nil {
				return err
			}
		}
		if t.Owner != "" {
			if err := tx.Outbox(t.Owner, fmt.Sprintf("spec v%d, reread", version), "", ticket); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s Spec) Reject(tx *store.Tx, id, reason string) (string, error) {
	var kind, state string
	if err := tx.QueryRow("SELECT kind,state FROM item WHERE id=?", id).Scan(&kind, &state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = store.NotFound{What: id}
		}
		return "", err
	}
	var p proposal
	var err error
	var version int
	var text string
	if kind == "clarified" && state == "open" {
		var body string
		if err := tx.QueryRow("SELECT p.body FROM log l JOIN item p ON p.id=json_extract(l.detail,'$.proposal') WHERE l.kind='clarification' AND json_extract(l.detail,'$.item')=? ORDER BY l.id DESC LIMIT 1", id).Scan(&body); err != nil {
			return "", err
		}
		p, err = proposalBody(body)
		if err != nil {
			return "", err
		}
		version, text, err = currentSpec(tx)
		if err != nil {
			return "", err
		}
		text, err = applySpecPatch(tx.Context(), text, p.Patch, true)
		if err != nil {
			var rejected store.Rejected
			if errors.As(err, &rejected) {
				return "", store.Rejected{Reason: "clarification cannot be reverted: propose a change"}
			}
			return "", err
		}
		if err := s.invalidate(tx, version+1, p.Tickets); err != nil {
			return "", err
		}
	} else {
		p, err = openProposal(tx, id)
		if err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec("UPDATE item SET state='rejected',answer=?,answered_by=?,answered_at=? WHERE id=?", reason, tx.Actor(), tx.At(), id); err != nil {
		return "", err
	}
	if err := tx.Taste(id, p.Why, "rejected", reason); err != nil {
		return "", err
	}
	if kind == "clarified" {
		if err := s.insert(tx, version+1, text, p.Tickets); err != nil {
			return "", err
		}
		return "applied", s.publish(version+1, text)
	}
	return "applied", nil
}
func (s Spec) insert(tx *store.Tx, version int, text string, affects []string) error {
	basis, err := repoGit(tx.Context(), s.GitDir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	reserved := reservedLine.FindAllString(text, -1)
	_, err = tx.Exec("INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(?,?,?,?,?,?,?)", version, text, strings.TrimSpace(string(basis)), stringArray(affects), stringArray(reserved), tx.At(), tx.Actor())
	return err
}

func (s Spec) publish(version int, text string) error {
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return err
	}
	// Store write transactions serialize publication through the fixed temporary path.
	path := filepath.Join(s.Dir, fmt.Sprintf("v%d.md", version))
	file, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(path + ".tmp")
	_, err = file.WriteString(text)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func patchError(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && (exit.ExitCode() == 1 || exit.ExitCode() == 128) {
		return store.Rejected{Reason: err.Error()}
	}
	return err
}

func applySpecPatch(ctx context.Context, text, patch string, reverse ...bool) (string, error) {
	dir, err := os.MkdirTemp("", "jax-spec-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if !strings.HasSuffix(patch, "\n") {
		patch += "\n"
	}
	if _, err := gitOutput(ctx, dir, "", env, "init", "-q"); err != nil {
		return "", err
	}
	stats, err := gitOutput(ctx, dir, patch, env, "apply", "--numstat", "-z", "-")
	if err != nil {
		return "", patchError(err)
	}
	if bytes.Count(stats, []byte{0}) != 1 {
		return "", store.Rejected{Reason: "patch must touch exactly one file"}
	}
	lines := strings.Split(patch, "\n")
	header := false
	for i := 0; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "diff --git ") {
			lines[i] = "diff --git a/spec.md b/spec.md"
		}
		if !header && strings.HasPrefix(lines[i], "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ") {
			lines[i], lines[i+1] = "--- a/spec.md", "+++ b/spec.md"
			header = true
			i++
		}
	}
	if !header {
		return "", store.Rejected{Reason: "patch must be a unified diff"}
	}
	if err := os.WriteFile(filepath.Join(dir, "spec.md"), []byte(text), 0600); err != nil {
		return "", err
	}
	args := []string{"apply", "--whitespace=nowarn"}
	if len(reverse) > 0 && reverse[0] {
		args = append(args, "-R")
	}
	if _, err := gitOutput(ctx, dir, strings.Join(lines, "\n"), env, append(args, "-")...); err != nil {
		return "", patchError(err)
	}
	result, err := os.ReadFile(filepath.Join(dir, "spec.md"))
	return string(result), err
}
