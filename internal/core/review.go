package core

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/stilloo/jax/internal/store"
)

type reviewFinding struct {
	ID                                string `toml:"id"`
	Severity, State, Evidence, Reason string
	TouchesSpec                       bool `toml:"touches_spec"`
}

func changedAfter(q SpecReader, id string, version int) (bool, error) {
	var changed bool
	err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM spec WHERE version>? AND EXISTS(SELECT 1 FROM json_each(affects) WHERE value IN (?, '*')))", version, id).Scan(&changed)
	return changed, err
}
func (f Factory) Review(tx *store.Tx, actor Actor, id string, claim, version, round int, head string, data []byte) (string, error) {
	var input struct {
		Families []string
		Finding  []reviewFinding
	}
	md, err := toml.Decode(string(data), &input)
	if err != nil {
		return "", store.Rejected{Reason: "invalid review: " + err.Error()}
	}
	if keys := md.Undecoded(); len(keys) > 0 {
		return "", store.Rejected{Reason: fmt.Sprintf("unknown review keys: %v", keys)}
	}
	if len(input.Families) == 0 {
		return "", store.Rejected{Reason: "review requires families"}
	}
	var savedHead, savedFamilies string
	var savedVersion int
	err = tx.QueryRow("SELECT head_sha,spec_version,families FROM review_round WHERE ticket=? AND claim=? AND round=?", id, claim, round).Scan(&savedHead, &savedVersion, &savedFamilies)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	rows, err := tx.Query("SELECT claim,round,finding,severity,state,COALESCE(evidence,''),COALESCE(reason,''),touches_spec FROM finding WHERE ticket=? ORDER BY rowid", id)
	if err != nil {
		return "", err
	}
	latest := map[string]reviewFinding{}
	prior := map[string]bool{}
	fixed := map[string]bool{}
	seen := map[string]bool{}
	var saved []reviewFinding
	highest := 0
	for rows.Next() {
		var c, r int
		var item reviewFinding
		if err := rows.Scan(&c, &r, &item.ID, &item.Severity, &item.State, &item.Evidence, &item.Reason, &item.TouchesSpec); err != nil {
			rows.Close()
			return "", err
		}
		latest[item.ID] = item
		n, _ := strconv.Atoi(strings.TrimPrefix(item.ID, "F-"))
		if n > highest {
			highest = n
		}
		if c == claim {
			if r < round {
				seen[item.ID] = true
				if item.State == "fixed" {
					fixed[item.ID] = true
				}
			}
			if r == round-1 && item.State == "open" {
				prior[item.ID] = true
			}
			if r == round {
				saved = append(saved, item)
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", err
	}
	reserved := map[string]bool{}
	for _, item := range input.Finding {
		if item.ID != "" {
			reserved[item.ID] = true
		}
	}
	ids := map[string]bool{}
	changes := []string{}
	needsHuman, waiverOnly, recurs, newHigh := false, false, false, false
	u := 0
	for i := range input.Finding {
		item := &input.Finding[i]
		if item.ID == "" {
			if exists && i < len(saved) {
				item.ID = saved[i].ID
			} else {
				for {
					highest++
					item.ID = fmt.Sprintf("F-%d", highest)
					if !reserved[item.ID] && !ids[item.ID] {
						break
					}
				}
			}
		}
		if ids[item.ID] {
			return "", store.Rejected{Reason: "duplicate finding: " + item.ID}
		}
		ids[item.ID] = true
		if item.Severity != "high" && item.Severity != "medium" && item.Severity != "low" {
			return "", store.Rejected{Reason: "invalid severity"}
		}
		if item.State != "open" && item.State != "fixed" && item.State != "waived" {
			return "", store.Rejected{Reason: "invalid finding state"}
		}
		if item.State == "fixed" && strings.TrimSpace(item.Evidence) == "" {
			return "", store.Rejected{Reason: "fixed finding needs evidence"}
		}
		if item.State == "waived" && strings.TrimSpace(item.Reason) == "" {
			return "", store.Rejected{Reason: "waived finding needs reason"}
		}
		if old, ok := latest[item.ID]; ok {
			if old.Severity != item.Severity {
				changes = append(changes, fmt.Sprintf("%s severity %s→%s", item.ID, old.Severity, item.Severity))
			}
			if old.TouchesSpec != item.TouchesSpec {
				changes = append(changes, fmt.Sprintf("%s touches_spec %t→%t", item.ID, old.TouchesSpec, item.TouchesSpec))
			}
		}
		if item.State == "waived" && (item.Severity == "high" || item.TouchesSpec) {
			waiverOnly = true
		}
		if item.State == "open" {
			if item.Severity != "low" {
				u++
			}
			if fixed[item.ID] {
				recurs = true
			}
		}
		if item.Severity == "high" && !seen[item.ID] {
			newHigh = true
		}
	}
	needsHuman = len(changes) > 0
	allowed, violation := Allowed(actor, "review", PermissionArgs{ReviewNeedsHuman: needsHuman, HumanWaiverOnly: waiverOnly})
	if !allowed {
		return "", store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	t, err := ReadTicket(tx, id)
	if err != nil {
		return "", err
	}
	if t.Claim != claim {
		return "", store.Rejected{Reason: "review requires current claim"}
	}
	if violation {
		if err := tx.Violation("human command"); err != nil {
			return "", err
		}
	}
	same := exists && savedHead == head && savedVersion == version && savedFamilies == stringArray(input.Families) && len(saved) == len(input.Finding)
	for i := range saved {
		if i >= len(input.Finding) || saved[i] != input.Finding[i] {
			same = false
		}
	}
	if same {
		return "no-op", nil
	}
	if t.Status != "done" {
		return "", store.Rejected{Reason: "review requires done ticket and current claim"}
	}
	current, _, err := currentSpec(tx)
	if err != nil {
		return "", err
	}
	if version > current {
		return "", store.Rejected{Reason: "review spec exceeds current version"}
	}
	changed, err := changedAfter(tx, id, version)
	if err != nil {
		return "", err
	}
	if changed {
		return "", store.Rejected{Reason: "review spec is obsolete"}
	}
	var last int
	if err := tx.QueryRow("SELECT COALESCE(MAX(round),0) FROM review_round WHERE ticket=? AND claim=?", id, claim).Scan(&last); err != nil {
		return "", err
	}
	if round != last+1 {
		return "", store.Rejected{Reason: "review round is not next"}
	}
	for finding := range prior {
		if !ids[finding] {
			return "", store.Rejected{Reason: "unresolved finding missing: " + finding}
		}
	}
	verdict := "continue"
	var previous [2]int
	var highs int
	if round >= 3 {
		for i := range previous {
			if err := tx.QueryRow("SELECT unresolved FROM review_round WHERE ticket=? AND claim=? AND round=?", id, claim, round-i-1).Scan(&previous[i]); err != nil {
				return "", err
			}
		}
		if err := tx.QueryRow("SELECT count(*) FROM finding WHERE ticket=? AND claim=? AND round IN (?,?) AND severity='high' AND state='open'", id, claim, round-1, round-2).Scan(&highs); err != nil {
			return "", err
		}
	}
	if u == 0 {
		verdict = "accepted"
	} else if (round >= 3 && u >= previous[0] && previous[0] >= previous[1]) || recurs || (round >= 3 && newHigh && highs == 0) {
		verdict = "stalled"
	}
	for _, detail := range changes {
		if err := tx.Log("review", "applied", detail); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec("INSERT INTO review_round(ticket,claim,round,spec_version,head_sha,families,unresolved,verdict,at,actor) VALUES(?,?,?,?,?,?,?,?,?,?)", id, claim, round, version, head, stringArray(input.Families), u, verdict, tx.At(), tx.Actor()); err != nil {
		return "", err
	}
	for _, item := range input.Finding {
		if _, err := tx.Exec("INSERT INTO finding(ticket,claim,round,finding,severity,state,evidence,reason,touches_spec) VALUES(?,?,?,?,?,?,?,?,?)", id, claim, round, item.ID, item.Severity, item.State, item.Evidence, item.Reason, item.TouchesSpec); err != nil {
			return "", err
		}
	}
	if verdict == "stalled" {
		if err := tx.CAS(id, t.Rev, "status='blocked', updated_at=?", tx.At()); err != nil {
			return "", err
		}
		current, _, err := currentSpec(tx)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec("INSERT INTO item(id,kind,ticket,body,spec_version,created_at,created_by) SELECT 'N-'||(COALESCE(MAX(CAST(substr(id,3) AS INTEGER)),0)+1),'stalled',?,?,?,?,? FROM item", id, fmt.Sprintf("review of %s stalled at round %d", id, round), current, tx.At(), tx.Actor()); err != nil {
			return "", err
		}
		if t.Owner != "" {
			if err := tx.Outbox(t.Owner, fmt.Sprintf("review of %s stalled; stop work on %s", id, id), ""); err != nil {
				return "", err
			}
			if err := f.EnsureAgents(tx); err != nil {
				return "", err
			}
			var hook sql.NullString
			if err := tx.QueryRow("SELECT last_hook_cwd FROM agent WHERE name=?", t.Owner).Scan(&hook); err != nil {
				return "", err
			}
			root := f.Worktree(id, claim)
			if hook.Valid && hook.String != "" {
				cwd := hook.String
				if real, err := filepath.EvalSymlinks(cwd); err == nil {
					cwd = real
				}
				if real, err := filepath.EvalSymlinks(root); err == nil {
					root = real
				}
				rel, err := filepath.Rel(root, cwd)
				if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					if _, err := tx.Exec("UPDATE agent SET stop_for=? WHERE name=?", fmt.Sprintf("%s/c%d:stall", id, claim), t.Owner); err != nil {
						return "", err
					}
				}
			}
		}
	}
	if verdict == "continue" {
		return fmt.Sprintf("continue; round %d of backstop 8", round), nil
	}
	return verdict, nil
}
