package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/stilloo/jax/internal/store"
)

type Spec struct{ RepoDir, Dir string }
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
func (s Spec) Freeze(tx *store.Tx, text string) (string, error) {
	version, current, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	if version > 0 && text == current {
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
	return "applied", s.save(tx, version+1, text, []string{"*"})
}
func (s Spec) Propose(tx *store.Tx, why string, tickets []string, patch string) (string, error) {
	if strings.Contains(why, "\n\n") {
		return "", store.Rejected{Reason: "proposal why must not contain a blank line"}
	}
	unique := make([]string, 0, len(tickets))
	seen := make(map[string]bool)
	for _, ticket := range tickets {
		if !seen[ticket] {
			unique = append(unique, ticket)
			seen[ticket] = true
		}
	}
	tickets = unique
	if len(tickets) == 0 || len(tickets) == 1 && tickets[0] == "" {
		return "", store.Rejected{Reason: "proposal must name at least one ticket"}
	}
	body := why + "\n\ntickets: " + strings.Join(tickets, ",") + "\n\n" + patch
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
		var status string
		if err := tx.QueryRow("SELECT status FROM ticket WHERE id=?", ticket).Scan(&status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = store.NotFound{What: ticket}
			}
			return "", err
		}
		if status == "merged" || status == "cancelled" {
			return "", store.Rejected{Reason: ticket + " is " + status}
		}
	}
	if _, err := applySpecPatch(tx.Context(), text, patch); err != nil {
		return "", err
	}
	var next int
	if err := tx.QueryRow("SELECT COALESCE(MAX(CAST(substr(id,3) AS INTEGER)),0)+1 FROM item").Scan(&next); err != nil {
		return "", err
	}
	id = fmt.Sprintf("N-%d", next)
	_, err = tx.Exec("INSERT INTO item(id,kind,body,spec_version,created_at,created_by) VALUES(?,'proposal',?,?,?,?)", id, body, version, tx.At(), tx.Actor())
	return id, err
}

// parseProposal is the single reader of the proposal body's stored format.
func parseProposal(body string) (why string, tickets []string, patch string, err error) {
	why, rest, ok := strings.Cut(body, "\n\ntickets: ")
	list, patch, complete := strings.Cut(rest, "\n\n")
	if !ok || !complete {
		return "", nil, "", store.Rejected{Reason: "invalid proposal body"}
	}
	return why, strings.Split(list, ","), patch, nil
}
func openProposal(tx *store.Tx, id string) (string, []string, string, error) {
	var kind, state, body string
	if err := tx.QueryRow("SELECT kind,state,body FROM item WHERE id=?", id).Scan(&kind, &state, &body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = store.NotFound{What: id}
		}
		return "", nil, "", err
	}
	if kind != "proposal" || state != "open" {
		return "", nil, "", store.Rejected{Reason: id + " is not an open proposal"}
	}
	return parseProposal(body)
}
func (s Spec) Accept(tx *store.Tx, id string) (string, error) {
	why, tickets, patch, err := openProposal(tx, id)
	if err != nil {
		return "", err
	}
	version, text, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	text, err = applySpecPatch(tx.Context(), text, patch)
	if err != nil {
		return "", err
	}
	for _, ticket := range tickets {
		var status string
		var owner sql.NullString
		var rev int
		if err := tx.QueryRow("SELECT status,owner,rev FROM ticket WHERE id=?", ticket).Scan(&status, &owner, &rev); err != nil {
			return "", err
		}
		if status == "merged" || status == "cancelled" {
			continue
		}
		if status == "done" || status == "needs_user" || status == "blocked" {
			if status == "done" {
				status = "assigned"
			}
			if err := tx.CAS(ticket, rev, "status=?, done_pr=NULL, done_head_sha=NULL, done_spec_version=NULL, done_family=NULL, updated_at=?", status, tx.At()); err != nil {
				return "", err
			}
		}
		if owner.Valid && owner.String != "" {
			if err := tx.Outbox(owner.String, fmt.Sprintf("spec v%d, reread", version+1), ""); err != nil {
				return "", err
			}
		}
	}
	if _, err := tx.Exec("UPDATE item SET state='accepted',answered_by=?,answered_at=? WHERE id=?", tx.Actor(), tx.At(), id); err != nil {
		return "", err
	}
	if err := tx.Taste(id, why, "accepted", why); err != nil {
		return "", err
	}
	return "applied", s.save(tx, version+1, text, tickets)
}
func (s Spec) Reject(tx *store.Tx, id, reason string) (string, error) {
	why, _, _, err := openProposal(tx, id)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec("UPDATE item SET state='rejected',answer=?,answered_by=?,answered_at=? WHERE id=?", reason, tx.Actor(), tx.At(), id); err != nil {
		return "", err
	}
	return "applied", tx.Taste(id, why, "rejected", reason)
}
func (s Spec) save(tx *store.Tx, version int, text string, affects []string) error {
	basis, err := specGit(tx.Context(), s.RepoDir, "", nil, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	reserved := reservedLine.FindAllString(text, -1)
	if reserved == nil {
		reserved = []string{}
	}
	reservedJSON, _ := json.Marshal(reserved)
	affectsJSON, _ := json.Marshal(affects)
	if _, err := tx.Exec("INSERT INTO spec(version,text,basis_commit,affects,reserved,created_at,actor) VALUES(?,?,?,?,?,?,?)", version, text, strings.TrimSpace(string(basis)), string(affectsJSON), string(reservedJSON), tx.At(), tx.Actor()); err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(s.Dir, ".spec-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(text)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), filepath.Join(s.Dir, fmt.Sprintf("v%d.md", version))); err != nil {
		return err
	}
	dir, err := os.Open(s.Dir)
	if err != nil {
		return err
	}
	err = dir.Sync()
	closeErr = dir.Close()
	if err != nil {
		return err
	}
	return closeErr
}
func specGit(ctx context.Context, dir, input string, env []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func patchError(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && (exit.ExitCode() == 1 || exit.ExitCode() == 128) {
		return store.Rejected{Reason: err.Error()}
	}
	return err
}

func applySpecPatch(ctx context.Context, text, patch string) (string, error) {
	dir, err := os.MkdirTemp("", "jax-spec-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if !strings.HasSuffix(patch, "\n") {
		patch += "\n"
	}
	if _, err := specGit(ctx, dir, "", env, "init", "-q"); err != nil {
		return "", err
	}
	stats, err := specGit(ctx, dir, patch, env, "apply", "--numstat", "-z", "-")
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
	if _, err := specGit(ctx, dir, strings.Join(lines, "\n"), env, "apply", "--whitespace=nowarn", "-"); err != nil {
		return "", patchError(err)
	}
	result, err := os.ReadFile(filepath.Join(dir, "spec.md"))
	return string(result), err
}
