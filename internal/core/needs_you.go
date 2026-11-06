// Package core defines the factory rules and their public read results.
package core

import (
	"context"
	"database/sql"
	"encoding/json"
)

type NeedsYou struct {
	Items      []NeedsYouItem    `json:"items"`
	ReadyPRs   []ReadyPR         `json:"ready_prs"`
	OrgChanges []json.RawMessage `json:"org_changes"`
}

type NeedsYouItem struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Ticket      string `json:"ticket"`
	Body        string `json:"body"`
	SpecVersion int    `json:"spec_version"`
	Urgent      bool   `json:"urgent"`
	CreatedAt   string `json:"created_at"`
	CreatedBy   string `json:"created_by"`
}

type ReadyPR struct {
	Ticket string `json:"ticket"`
	PR     int    `json:"pr"`
	Head   string `json:"head"`
	At     string `json:"at"`
}

func (f Factory) NeedsYou(ctx context.Context) (NeedsYou, error) {
	return needsYou(ctx, f.Store.DB)
}
func needsYou(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (NeedsYou, error) {
	n := NeedsYou{Items: []NeedsYouItem{}, ReadyPRs: []ReadyPR{}, OrgChanges: []json.RawMessage{}}
	rows, err := q.QueryContext(ctx, "SELECT id,kind,COALESCE(ticket,''),body,spec_version,urgent,created_at,created_by FROM item WHERE state='open' ORDER BY urgent DESC,created_at,CAST(substr(id,3) AS INTEGER)")
	if err != nil {
		return n, err
	}
	defer rows.Close()
	for rows.Next() {
		var item NeedsYouItem
		if err := rows.Scan(&item.ID, &item.Kind, &item.Ticket, &item.Body, &item.SpecVersion, &item.Urgent, &item.CreatedAt, &item.CreatedBy); err != nil {
			return n, err
		}
		n.Items = append(n.Items, item)
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	rows.Close()
	rows, err = q.QueryContext(ctx, `SELECT t.id,t.done_pr,t.done_head_sha,g.at FROM ticket AS t JOIN log AS g ON g.id=(SELECT MAX(l.id) FROM log AS l WHERE l.kind='gate' AND l.ticket=t.id AND json_extract(l.detail,'$.pr')=t.done_pr) WHERE t.status='done' AND g.result='pass' AND json_extract(g.detail,'$.head')=t.done_head_sha ORDER BY t.id`)
	if err != nil {
		return n, err
	}
	defer rows.Close()
	for rows.Next() {
		var pr ReadyPR
		if err := rows.Scan(&pr.Ticket, &pr.PR, &pr.Head, &pr.At); err != nil {
			return n, err
		}
		n.ReadyPRs = append(n.ReadyPRs, pr)
	}
	return n, rows.Err()
}
