package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

func replaceDependencies(deps, ids []string, old string) []string {
	out := []string{}
	for _, id := range deps {
		if id == old {
			for _, next := range ids {
				if !slices.Contains(out, next) {
					out = append(out, next)
				}
			}
		} else if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}
func (f Factory) replaceTicket(tx *store.Tx, id string, epoch int, tickets []ticketInput) error {
	t, err := ReadTicket(tx, id)
	if err != nil {
		return err
	}
	if t.Status == "merged" || t.Status == "cancelled" {
		return store.Rejected{Reason: "replacement target is " + t.Status}
	}
	var sourceEpoch int
	var owns string
	if err := tx.QueryRow("SELECT epoch,owns FROM ticket WHERE id=?", id).Scan(&sourceEpoch, &owns); err != nil {
		return err
	}
	if sourceEpoch != epoch {
		return store.Rejected{Reason: "replacement target is not in current epoch"}
	}
	var expected []string
	if err := json.Unmarshal([]byte(owns), &expected); err != nil {
		return err
	}
	var ids, actual []string
	for _, child := range tickets {
		ids = append(ids, child.ID)
		for _, own := range child.Owns {
			if !slices.Contains(actual, own) {
				actual = append(actual, own)
			}
		}
	}
	var missing, extra []string
	for _, own := range expected {
		if !slices.Contains(actual, own) {
			missing = append(missing, own)
		}
	}
	for _, own := range actual {
		if !slices.Contains(expected, own) {
			extra = append(extra, own)
		}
	}
	if len(missing)+len(extra) > 0 {
		sort.Strings(missing)
		sort.Strings(extra)
		return store.Rejected{Reason: fmt.Sprintf("replacement owns differ: missing %s; extra %s", strings.Join(missing, ","), strings.Join(extra, ","))}
	}
	stop := false
	if t.Owner != "" {
		working, err := WorkingIn(tx, t.Owner)
		if err != nil {
			return err
		}
		stop = t.Status == "in_progress" || slices.Contains(working, id)
	}
	if err := tx.CAS(id, t.Rev, "status='cancelled',owner=NULL,updated_at=?", tx.At()); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE item SET state='closed',answer=?,answered_by=?,answered_at=? WHERE ticket=? AND state='open'", "replaced by "+strings.Join(ids, ","), tx.Actor(), tx.At(), id); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT id,deps FROM ticket")
	if err := eachRow(rows, err, func() error {
		var target, raw string
		if err := rows.Scan(&target, &raw); err != nil {
			return err
		}
		var deps []string
		if err := json.Unmarshal([]byte(raw), &deps); err != nil {
			return err
		}
		if !slices.Contains(deps, id) {
			return nil
		}
		_, err := tx.Exec("UPDATE ticket SET deps=?,rev=rev+1,updated_at=? WHERE id=?", stringArray(replaceDependencies(deps, ids, id)), tx.At(), target)
		return err
	}); err != nil {
		return err
	}
	for i := range tickets {
		tickets[i].Deps = replaceDependencies(tickets[i].Deps, ids, id)
	}
	if stop {
		if _, err := tx.Exec("UPDATE agent SET stop_for=? WHERE name=?", fmt.Sprintf("%s/c%d:lost", id, t.Claim), t.Owner); err != nil {
			return err
		}
		return tx.Outbox(t.Owner, id+" replaced, stop", "", "")
	}
	return nil
}
