package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/stilloo/jax/internal/store"
)

type Factory struct {
	Store  *store.Store
	Config Config
	window *passWindow
}
type Ticket struct {
	ID, Status, Owner            string
	Claim, Rev, SpecRead         int
	Deps                         []string
	DonePR, DoneSpec             sql.NullInt64
	DoneRef, DoneSHA, DoneFamily sql.NullString
}

func ReadTicket(q SpecReader, id string) (Ticket, error) {
	t := Ticket{ID: id}
	var deps string
	err := q.QueryRow("SELECT status,COALESCE(owner,''),claim,rev,spec_read,deps,done_pr,COALESCE(done_ref,CAST(done_pr AS TEXT)),done_head_sha,done_spec_version,done_family FROM ticket WHERE id=?", id).Scan(&t.Status, &t.Owner, &t.Claim, &t.Rev, &t.SpecRead, &deps, &t.DonePR, &t.DoneRef, &t.DoneSHA, &t.DoneSpec, &t.DoneFamily)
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

func ValidTicketID(id string) bool { return ticketID.MatchString(id) }

var ticketID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type ticketInput struct {
	ID, Title, Body string
	Owns, Deps      []string
	Size            string
	ExternalID      string `toml:"external_id"`
}

func (f Factory) AddTickets(tx *store.Tx, data []byte, replaces ...string) (string, error) {
	var target string
	if len(replaces) > 0 {
		target = replaces[0]
	}
	_, err := f.addTickets(tx, data, target, "")
	if err != nil {
		return "", err
	}
	return "applied", nil
}

func (f Factory) addTickets(tx *store.Tx, data []byte, replaces, addedBy string) ([]ticketInput, error) {
	version, text, err := currentSpec(tx)
	if err != nil {
		return nil, err
	}
	if version == 0 {
		return nil, store.NotFound{What: "spec"}
	}
	epoch, err := Epoch(tx)
	if err != nil {
		return nil, err
	}
	var input struct{ Ticket []ticketInput }
	if _, err := toml.Decode(string(data), &input); err != nil {
		return nil, store.Rejected{Reason: "invalid tickets: " + err.Error()}
	}
	if replaces != "" {
		if err := f.replaceTicket(tx, replaces, epoch, input.Ticket); err != nil {
			return nil, err
		}
	}
	graph := make(map[string][]string)
	owners := make(map[string]string)
	rows, err := tx.Query("SELECT id,deps,CASE WHEN epoch=? AND status<>'cancelled' THEN owns ELSE '[]' END FROM ticket", epoch)
	if err := eachRow(rows, err, func() error {
		var id, deps, owns string
		var dependencies, items []string
		if err := rows.Scan(&id, &deps, &owns); err != nil {
			return err
		}
		if err := errors.Join(json.Unmarshal([]byte(deps), &dependencies), json.Unmarshal([]byte(owns), &items)); err != nil {
			return err
		}
		graph[id] = dependencies
		for _, item := range items {
			owners[item] = id
		}
		return nil
	}); err != nil {
		return nil, err
	}
	known := make(map[string]bool)
	for _, item := range requirementLine.FindAllString(text, -1) {
		known[strings.Trim(item, "[]")] = true
	}
	for _, t := range input.Ticket {
		if !ticketID.MatchString(t.ID) {
			return nil, store.Rejected{Reason: "invalid ticket id: " + t.ID}
		}
		if _, exists := graph[t.ID]; exists {
			return nil, store.Rejected{Reason: "duplicate ticket: " + t.ID}
		}
		graph[t.ID] = t.Deps
		for _, item := range t.Owns {
			if !known[item] {
				return nil, store.Rejected{Reason: "unknown spec item: " + item}
			}
			if owner, exists := owners[item]; exists && owner != t.ID {
				return nil, store.Rejected{Reason: item + " already owned by " + owner}
			}
			owners[item] = t.ID
		}
	}
	for id, deps := range graph {
		for _, dep := range deps {
			if _, exists := graph[dep]; !exists {
				return nil, store.Rejected{Reason: "missing dependency " + dep + " for " + id}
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
			return nil, store.Rejected{Reason: "dependency cycle"}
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
		return nil, store.Rejected{Reason: "uncovered spec items: " + strings.Join(uncovered, ",")}
	}
	for _, t := range input.Ticket {
		if t.Size == "" {
			t.Size = "m"
		}
		if _, err := tx.Exec("INSERT INTO ticket(id,title,body,epoch,owns,deps,size,external_id,status,spec_read,updated_at,added_by) VALUES(?,?,?,?,?,?,?,NULLIF(?,''),'open',?,?,NULLIF(?,''))", t.ID, t.Title, t.Body, epoch, stringArray(t.Owns), stringArray(t.Deps), t.Size, t.ExternalID, version, tx.At(), addedBy); err != nil {
			return nil, err
		}
	}
	// The cut is done: freezes may take the epoch again, and each architect
	// whose cut this was gets a fresh session for its next idea.
	rows, err = tx.Query("DELETE FROM kv WHERE key LIKE 'cut_pending:%' RETURNING key")
	var cut []string
	if err := eachRow(rows, err, func() error { var key string; err := rows.Scan(&key); cut = append(cut, key); return err }); err != nil {
		return nil, err
	}
	for _, key := range cut {
		if err := setKV(tx, "restart_pending:"+strings.TrimPrefix(key, "cut_pending:"), "cut"); err != nil {
			return nil, err
		}
	}
	return input.Ticket, nil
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
	branch, err := f.TicketBranch(f.Store.DB, id, t.Claim)
	if err != nil {
		return base, err
	}
	out, err := repoGit(ctx, f.Store.RepoPath, "ls-remote", "origin", "refs/heads/"+branch)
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
	a, found := f.Config.Agent(target)
	if !found {
		return "", store.NotFound{What: target}
	}
	a, err = appliedConfig(tx, a)
	if err != nil {
		return "", err
	}
	if a.Role != "worker" {
		return "", store.Rejected{Reason: "agent is not a worker"}
	}
	if ok, err := available(tx, target, true); err != nil {
		return "", err
	} else if !ok {
		return "", store.Rejected{Reason: "worker is not available: " + target}
	}
	branch := resolveBranch(f.Config.Branch, id, t.Claim+1)
	var collision string
	err = tx.QueryRow(`SELECT substr(key,length('branch:')+1) FROM kv WHERE key LIKE 'branch:%' AND value=? AND key<>? ORDER BY key LIMIT 1`, branch, branchKey(id, t.Claim+1)).Scan(&collision)
	if err == nil {
		return "", store.Rejected{Reason: fmt.Sprintf("branch %s is already recorded for claim %s", branch, collision)}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	version, _, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	status := "assigned"
	if t.Status == "needs_user" || t.Status == "blocked" {
		status = t.Status
	}
	stopOld, err := workingOn(tx, t.Owner, id)
	if err != nil {
		return "", err
	}
	if err := cancelTicketSets(tx, id, "ticket assigned"); err != nil {
		return "", err
	}
	claim := t.Claim + 1
	if err := tx.CAS(id, t.Rev, "owner=?, claim=?, status=?, spec_read=?, done_pr=NULL, done_ref=NULL, done_head_sha=NULL, done_spec_version=NULL, done_family=NULL, updated_at=?", target, claim, status, version, tx.At()); err != nil {
		return "", err
	}
	if _, err := tx.Exec("INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES(?,?,?,?,?)", id, claim, target, base.SHA, tx.At()); err != nil {
		return "", err
	}
	if _, err := tx.Exec("UPDATE agent SET nudged_at=? WHERE name=?", tx.At(), target); err != nil {
		return "", err
	}
	if err := setKV(tx, branchKey(id, claim), branch); err != nil {
		return "", err
	}
	if len(f.Config.WorktreeSetup) > 0 {
		if err := setKV(tx, setupPendingKey(id, claim), "pending"); err != nil {
			return "", err
		}
	}
	tx.AddEffect(store.Effect{Kind: "worktree", Ticket: id, Claim: claim})
	if err := tx.Outbox(target, fmt.Sprintf("%s assigned, claim %d; run jax whoami", id, claim), fmt.Sprintf("%s/c%d", id, claim), id); err != nil {
		return "", err
	}
	if _, err := tx.Exec("DELETE FROM kv WHERE key IN (?,?,?,?,?)", "sched_owner_since:"+id, "sched_dispatch_rung:"+id, "sched_human_rung:"+id, "sched_waiting_since:"+id, "sched_rung:"+id); err != nil {
		return "", err
	}
	if stopOld {
		return "applied", stopFor(tx, t.Owner, fmt.Sprintf("%s/c%d:lost", id, t.Claim), id+" reassigned, stop")
	}
	return "applied", nil
}

func uniqueStrings(values []string) []string {
	out := []string{}
	for _, value := range values {
		if !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}
