// Package core defines the factory rules and their public read results.
package core

import "encoding/json"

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

// MarshalJSON keeps empty collections as arrays, including for the zero value.
func (n NeedsYou) MarshalJSON() ([]byte, error) {
	type plain NeedsYou
	if n.Items == nil {
		n.Items = []NeedsYouItem{}
	}
	if n.ReadyPRs == nil {
		n.ReadyPRs = []ReadyPR{}
	}
	if n.OrgChanges == nil {
		n.OrgChanges = []json.RawMessage{}
	}
	return json.Marshal(plain(n))
}
