package core

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/stilloo/jax/internal/store"
)

type heldTickets struct {
	Epoch    int    `json:"epoch"`
	Replaces string `json:"replaces"`
	TOML     string `json:"toml"`
}

func addedTicketCount(q SpecReader, scheduler string) (int, error) {
	epoch, err := Epoch(q)
	if err != nil {
		return 0, err
	}
	var count int
	err = q.QueryRow("SELECT count(*) FROM ticket WHERE epoch=? AND added_by=?", epoch, scheduler).Scan(&count)
	return count, err
}

func (f Factory) AddTicketsAs(tx *store.Tx, actor Actor, data []byte, replaces string) (string, error) {
	if err := f.Permission(tx, actor, "ticket add", PermissionArgs{}); err != nil {
		return "", err
	}
	if actor.Role == "dispatcher" && replaces == "" {
		mode, err := scheduleMode(tx)
		if err != nil {
			return "", err
		}
		if mode == "agent" && f.schedulerLive(tx) {
			return "", store.Rejected{Reason: "in agent mode the dispatcher adds tickets only with --replaces; ask the scheduler"}
		}
	}
	addedBy := ""
	switch actor.Role {
	case "human", "dispatcher":
		addedBy = actor.Role
	case "scheduler":
		var input struct{ Ticket []ticketInput }
		if _, err := toml.Decode(string(data), &input); err != nil {
			return "", store.Rejected{Reason: "invalid tickets: " + err.Error()}
		}
		if replaces == "" {
			for _, ticket := range input.Ticket {
				if len(ticket.Owns) > 0 {
					return "", store.Rejected{Reason: ticket.ID + ": a ticket the scheduler adds owns no spec items unless it uses --replaces"}
				}
			}
		} else {
			target, err := ReadTicket(tx, replaces)
			if err != nil {
				return "", err
			}
			if target.Status != "open" {
				return "", store.Rejected{Reason: replaces + " is " + target.Status + "; the scheduler replaces only open tickets"}
			}
		}
		count, err := addedTicketCount(tx, actor.Name)
		if err != nil {
			return "", err
		}
		cap := f.Config.addedTicketCap()
		if count+len(input.Ticket) > cap {
			if err := tx.DryRun(func() error {
				_, err := f.addTickets(tx, data, replaces, actor.Name)
				return err
			}); err != nil {
				return "", err
			}
			epoch, err := Epoch(tx)
			if err != nil {
				return "", err
			}
			var titles []string
			for _, ticket := range input.Ticket {
				titles = append(titles, ticket.ID+" "+ticket.Title)
			}
			body := fmt.Sprintf("over the cap of %d in epoch %d: %s", cap, epoch, strings.Join(titles, "; "))
			if replaces != "" {
				body += " (replaces " + replaces + ")"
			}
			id, err := addItem(tx, "tickets", "", body, false)
			if err != nil {
				return "", err
			}
			value, err := json.Marshal(heldTickets{Epoch: epoch, Replaces: replaces, TOML: string(data)})
			if err != nil {
				return "", err
			}
			if err := setKV(tx, "tickets:"+id, string(value)); err != nil {
				return "", err
			}
			return fmt.Sprintf("held %s: over the cap of %d; waiting for the human", id, cap), nil
		}
		addedBy = actor.Name
	}
	tickets, err := f.addTickets(tx, data, replaces, addedBy)
	if err != nil {
		return "", err
	}
	if actor.Role == "scheduler" {
		for _, ticket := range tickets {
			if _, err := addItem(tx, "added", ticket.ID, ticket.ID+" added by "+actor.Name+": "+ticket.Title, false); err != nil {
				return "", err
			}
		}
	}
	return "applied", nil
}

func ticketItemKind(tx *store.Tx, id string) (string, error) {
	var kind string
	err := tx.QueryRow("SELECT kind FROM item WHERE id=?", id).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		err = store.NotFound{What: id}
	}
	return kind, err
}

func (f Factory) SpecAccept(tx *store.Tx, spec Spec, actor Actor, id string) (string, error) {
	kind, err := ticketItemKind(tx, id)
	if err != nil {
		return "", err
	}
	if kind == "tickets" {
		return f.acceptHeld(tx, actor, id)
	}
	return spec.Accept(tx, id, actor)
}

func (f Factory) SpecReject(tx *store.Tx, spec Spec, id, reason string) (string, error) {
	kind, err := ticketItemKind(tx, id)
	if err != nil {
		return "", err
	}
	if kind == "tickets" {
		return f.rejectHeld(tx, id, reason)
	}
	return spec.Reject(tx, id, reason)
}

func openHeld(tx *store.Tx, id string) error {
	var state string
	if err := tx.QueryRow("SELECT state FROM item WHERE id=?", id).Scan(&state); err != nil {
		return err
	}
	if state != "open" {
		return store.Rejected{Reason: id + " is not open"}
	}
	return nil
}

func (f Factory) acceptHeld(tx *store.Tx, actor Actor, id string) (string, error) {
	if err := f.Permission(tx, actor, "spec accept", PermissionArgs{}); err != nil {
		return "", err
	}
	if err := openHeld(tx, id); err != nil {
		return "", err
	}
	var value string
	if err := tx.QueryRow("SELECT value FROM kv WHERE key=?", "tickets:"+id).Scan(&value); err != nil {
		return "", err
	}
	var held heldTickets
	if err := json.Unmarshal([]byte(value), &held); err != nil {
		return "", err
	}
	epoch, err := Epoch(tx)
	if err != nil {
		return "", err
	}
	if epoch != held.Epoch {
		return "", store.Rejected{Reason: fmt.Sprintf("%s was for epoch %d; ask the scheduler to resubmit", id, held.Epoch)}
	}
	tickets, err := f.addTickets(tx, []byte(held.TOML), held.Replaces, "human")
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec("UPDATE item SET state='accepted',answered_by=?,answered_at=? WHERE id=?", tx.Actor(), tx.At(), id); err != nil {
		return "", err
	}
	var ids []string
	for _, ticket := range tickets {
		ids = append(ids, ticket.ID)
	}
	return "applied", f.ringHeldResult(tx, id+" accepted: "+strings.Join(ids, ", ")+" added")
}

func (f Factory) rejectHeld(tx *store.Tx, id, reason string) (string, error) {
	if err := openHeld(tx, id); err != nil {
		return "", err
	}
	if _, err := tx.Exec("UPDATE item SET state='rejected',answer=?,answered_by=?,answered_at=? WHERE id=?", reason, tx.Actor(), tx.At(), id); err != nil {
		return "", err
	}
	return "applied", f.ringHeldResult(tx, id+" rejected: "+reason)
}

func (f Factory) ringHeldResult(tx *store.Tx, text string) error {
	mode, err := scheduleMode(tx)
	if err != nil || mode != "agent" {
		return err
	}
	return f.ringScheduler(tx, text, "")
}
