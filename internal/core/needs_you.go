// Package core defines the factory rules and their public read results.
package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
)

type NeedsYou struct {
	Items      []NeedsYouItem    `json:"items"`
	Ready      []ReadyRef        `json:"ready"`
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

type ReadyRef struct {
	Ticket string `json:"ticket"`
	Ref    string `json:"ref"`
	Head   string `json:"head"`
	At     string `json:"at"`
}
type ReadyPR struct {
	ReadyRef
	PR *int `json:"pr,omitempty"`
}

func (f Factory) NeedsYou(ctx context.Context) (NeedsYou, error) {
	return needsYou(ctx, f.Store.DB)
}
func needsYou(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (NeedsYou, error) {
	n := NeedsYou{Ready: []ReadyRef{}, Items: []NeedsYouItem{}, ReadyPRs: []ReadyPR{}, OrgChanges: []json.RawMessage{}}
	rows, err := q.QueryContext(ctx, "SELECT id,kind,COALESCE(ticket,''),body,spec_version,urgent,created_at,created_by FROM item WHERE state='open' ORDER BY urgent DESC,created_at,CAST(substr(id,3) AS INTEGER)")
	if err := eachRow(rows, err, func() error {
		var item NeedsYouItem
		err := rows.Scan(&item.ID, &item.Kind, &item.Ticket, &item.Body, &item.SpecVersion, &item.Urgent, &item.CreatedAt, &item.CreatedBy)
		n.Items = append(n.Items, item)
		return err
	}); err != nil {
		return n, err
	}
	rows, err = q.QueryContext(ctx, `SELECT t.id,COALESCE(t.done_ref,CAST(t.done_pr AS TEXT)),t.done_head_sha,g.at FROM ticket AS t JOIN log AS g ON g.id=(SELECT MAX(l.id) FROM log AS l WHERE l.kind='gate' AND l.ticket=t.id AND l.claim=t.claim AND json_extract(l.detail,'$.ref')=COALESCE(t.done_ref,CAST(t.done_pr AS TEXT))) WHERE t.status='done' AND NOT EXISTS(SELECT 1 FROM item WHERE ticket=t.id AND kind='ref_closed' AND state='open') AND g.at > COALESCE((SELECT value FROM kv WHERE key='overruled:'||t.id),'') AND g.result='pass' AND json_extract(g.detail,'$.head')=t.done_head_sha ORDER BY t.id`)
	err = eachRow(rows, err, func() error {
		var ref ReadyRef
		err := rows.Scan(&ref.Ticket, &ref.Ref, &ref.Head, &ref.At)
		n.Ready = append(n.Ready, ref)
		pr := ReadyPR{ReadyRef: ref}
		if number, e := strconv.Atoi(ref.Ref); e == nil {
			pr.PR = &number
		}
		n.ReadyPRs = append(n.ReadyPRs, pr)
		return err
	})
	if err != nil {
		return n, err
	}
	rows, err = q.QueryContext(ctx, "SELECT id,at,actor,detail FROM log WHERE kind='org_change' AND id>COALESCE((SELECT CAST(value AS INTEGER) FROM kv WHERE key='last_digest_log_id'),0) ORDER BY id")
	err = eachRow(rows, err, func() error {
		var id int64
		var at, actor, detail string
		if err := rows.Scan(&id, &at, &actor, &detail); err != nil {
			return err
		}
		row, err := json.Marshal(map[string]any{"id": id, "at": at, "agent": actor, "detail": json.RawMessage(detail)})
		if err == nil {
			n.OrgChanges = append(n.OrgChanges, row)
		}
		return err
	})
	return n, err
}
