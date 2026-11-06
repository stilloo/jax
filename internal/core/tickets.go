package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/stilloo/jax/internal/store"
)

type Factory struct {
	Store  *store.Store
	Config Config
}
type Ticket struct {
	ID, Status, Owner    string
	Claim, Rev, SpecRead int
	Deps                 []string
	DonePR, DoneSpec     sql.NullInt64
	DoneSHA, DoneFamily  sql.NullString
}

func ReadTicket(q SpecReader, id string) (Ticket, error) {
	t := Ticket{ID: id}
	var deps string
	err := q.QueryRow("SELECT status,COALESCE(owner,''),claim,rev,spec_read,deps,done_pr,done_head_sha,done_spec_version,done_family FROM ticket WHERE id=?", id).Scan(&t.Status, &t.Owner, &t.Claim, &t.Rev, &t.SpecRead, &deps, &t.DonePR, &t.DoneSHA, &t.DoneSpec, &t.DoneFamily)
	if errors.Is(err, sql.ErrNoRows) {
		return t, store.NotFound{What: id}
	}
	if err == nil {
		err = json.Unmarshal([]byte(deps), &t.Deps)
	}
	return t, err
}
func (f Factory) EnsureAgents(tx *store.Tx) error {
	for _, a := range f.Config.Agents {
		if _, err := tx.Exec("INSERT OR IGNORE INTO agent(name) VALUES(?)", a.Name); err != nil {
			return err
		}
	}
	return nil
}
func stringArray(values []string) string {
	if values == nil {
		values = []string{}
	}
	data, _ := json.Marshal(values)
	return string(data)
}

var ticketID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type ticketInput struct {
	ID, Title, Body string
	Owns, Deps      []string
	Size            string
	ExternalID      string `toml:"external_id"`
}

func (f Factory) AddTickets(tx *store.Tx, data []byte) (string, error) {
	version, text, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	if version == 0 {
		return "", store.NotFound{What: "spec"}
	}
	epoch, err := Epoch(tx)
	if err != nil {
		return "", err
	}
	var input struct{ Ticket []ticketInput }
	if _, err := toml.Decode(string(data), &input); err != nil {
		return "", store.Rejected{Reason: "invalid tickets: " + err.Error()}
	}
	graph := make(map[string][]string)
	owners := make(map[string]string)
	rows, err := tx.Query("SELECT id,deps,owns,epoch,status FROM ticket")
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id, deps, owns, status string
		var e int
		if err := rows.Scan(&id, &deps, &owns, &e, &status); err != nil {
			rows.Close()
			return "", err
		}
		var dependencies, items []string
		if err := json.Unmarshal([]byte(deps), &dependencies); err != nil {
			rows.Close()
			return "", err
		}
		if err := json.Unmarshal([]byte(owns), &items); err != nil {
			rows.Close()
			return "", err
		}
		graph[id] = dependencies
		if e == epoch && status != "cancelled" {
			for _, item := range items {
				owners[item] = id
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", err
	}
	known := make(map[string]bool)
	for _, item := range requirementLine.FindAllString(text, -1) {
		known[strings.Trim(item, "[]")] = true
	}
	for _, t := range input.Ticket {
		if !ticketID.MatchString(t.ID) {
			return "", store.Rejected{Reason: "invalid ticket id: " + t.ID}
		}
		if _, exists := graph[t.ID]; exists {
			return "", store.Rejected{Reason: "duplicate ticket: " + t.ID}
		}
		graph[t.ID] = t.Deps
		for _, item := range t.Owns {
			if !known[item] {
				return "", store.Rejected{Reason: "unknown spec item: " + item}
			}
			if owner, exists := owners[item]; exists && owner != t.ID {
				return "", store.Rejected{Reason: item + " already owned by " + owner}
			}
			owners[item] = t.ID
		}
	}
	for id, deps := range graph {
		for _, dep := range deps {
			if _, exists := graph[dep]; !exists {
				return "", store.Rejected{Reason: "missing dependency " + dep + " for " + id}
			}
		}
	}
	state := make(map[string]int)
	var cycle func(string) bool
	cycle = func(id string) bool {
		if state[id] == 1 {
			return true
		}
		if state[id] == 2 {
			return false
		}
		state[id] = 1
		for _, dep := range graph[id] {
			if cycle(dep) {
				return true
			}
		}
		state[id] = 2
		return false
	}
	for id := range graph {
		if cycle(id) {
			return "", store.Rejected{Reason: "dependency cycle"}
		}
	}
	var uncovered []string
	for item := range known {
		if _, exists := owners[item]; !exists {
			uncovered = append(uncovered, item)
		}
	}
	if len(uncovered) > 0 {
		sort.Strings(uncovered)
		return "", store.Rejected{Reason: "uncovered spec items: " + strings.Join(uncovered, ",")}
	}
	for _, t := range input.Ticket {
		if t.Size == "" {
			t.Size = "m"
		}
		if _, err := tx.Exec("INSERT INTO ticket(id,title,body,epoch,owns,deps,size,external_id,status,spec_read,updated_at) VALUES(?,?,?,?,?,?,?,NULLIF(?,''),'open',?,?)", t.ID, t.Title, t.Body, epoch, stringArray(t.Owns), stringArray(t.Deps), t.Size, t.ExternalID, version, tx.At()); err != nil {
			return "", err
		}
	}
	return "applied", nil
}

type AssignmentBase struct {
	Claim, Rev int
	SHA        string
	Err        error
}

func (f Factory) PrepareAssign(ctx context.Context, id string) (AssignmentBase, error) {
	t, err := ReadTicket(f.Store.DB, id)
	if err != nil {
		return AssignmentBase{}, err
	}
	base := AssignmentBase{Claim: t.Claim, Rev: t.Rev}
	out, err := repoGit(ctx, f.Store.RepoPath, "ls-remote", "origin", fmt.Sprintf("refs/heads/jax/%s-c%d", id, t.Claim))
	if err != nil {
		return base, err
	}
	if len(strings.Fields(string(out))) == 0 {
		out, err = repoGit(ctx, f.Store.RepoPath, "ls-remote", "origin", "HEAD")
		if err != nil {
			return base, err
		}
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return base, fmt.Errorf("origin has no HEAD")
	}
	base.SHA = fields[0]
	return base, nil
}
func (f Factory) Assign(tx *store.Tx, id, target string, base AssignmentBase) (string, error) {
	t, err := ReadTicket(tx, id)
	if err != nil {
		return "", err
	}
	if t.Owner == target {
		return "no-op", nil
	}
	if base.Err != nil {
		return "", base.Err
	}
	if t.Claim != base.Claim || t.Rev != base.Rev {
		return "", store.Retry{}
	}
	if t.Status == "merged" || t.Status == "cancelled" {
		return "", store.Rejected{Reason: "ticket is " + t.Status}
	}
	for _, dep := range t.Deps {
		dependency, err := ReadTicket(tx, dep)
		if err != nil {
			return "", err
		}
		if dependency.Status != "merged" {
			return "", store.Rejected{Reason: "dependency is not merged: " + dep}
		}
	}
	if err := f.EnsureAgents(tx); err != nil {
		return "", err
	}
	worker := false
	found := false
	for _, a := range f.Config.Agents {
		if a.Name == target {
			found = true
			worker = a.Role == "worker"
		}
	}
	if !found {
		return "", store.NotFound{What: target}
	}
	if !worker {
		return "", store.Rejected{Reason: "agent is not a worker"}
	}
	var desired string
	var stopped sql.NullString
	var busy int
	if err := tx.QueryRow("SELECT desired,stop_for FROM agent WHERE name=?", target).Scan(&desired, &stopped); err != nil {
		return "", err
	}
	if err := tx.QueryRow("SELECT count(*) FROM ticket WHERE owner=? AND status IN ('assigned','in_progress')", target).Scan(&busy); err != nil {
		return "", err
	}
	if desired != "running" || stopped.String != "" || busy > 0 {
		return "", store.Rejected{Reason: "worker is not available: " + target}
	}
	version, _, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	status := "assigned"
	if t.Status == "needs_user" || t.Status == "blocked" {
		status = t.Status
	}
	claim := t.Claim + 1
	if err := tx.CAS(id, t.Rev, "owner=?, claim=?, status=?, spec_read=?, done_pr=NULL, done_head_sha=NULL, done_spec_version=NULL, done_family=NULL, updated_at=?", target, claim, status, version, tx.At()); err != nil {
		return "", err
	}
	if _, err := tx.Exec("INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES(?,?,?,?,?)", id, claim, target, base.SHA, tx.At()); err != nil {
		return "", err
	}
	if _, err := tx.Exec("UPDATE agent SET nudged_at=? WHERE name=?", tx.At(), target); err != nil {
		return "", err
	}
	tx.AddEffect(store.Effect{Kind: "worktree", Ticket: id, Claim: claim})
	if err := tx.Outbox(target, fmt.Sprintf("%s assigned, claim %d; run jax whoami", id, claim), fmt.Sprintf("%s/c%d", id, claim)); err != nil {
		return "", err
	}
	if t.Status == "in_progress" && t.Owner != "" {
		if _, err := tx.Exec("UPDATE agent SET stop_for=? WHERE name=?", fmt.Sprintf("%s/c%d:lost", id, t.Claim), t.Owner); err != nil {
			return "", err
		}
		if err := tx.Outbox(t.Owner, id+" reassigned, stop", ""); err != nil {
			return "", err
		}
	}
	return "applied", nil
}
