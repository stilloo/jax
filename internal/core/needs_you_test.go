package core

import (
	"encoding/json"
	"testing"
)

func TestEmptyNeedsYouJSON(t *testing.T) {
	data, err := json.Marshal(NeedsYou{})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"items":[],"ready_prs":[],"org_changes":[]}` {
		t.Fatalf("empty needs-you = %s", data)
	}
}

func TestNeedsYouJSONFields(t *testing.T) {
	want := `{"items":[{"id":"N-1","kind":"question","ticket":"T-1","body":"Which?","spec_version":1,"urgent":true,"created_at":"2026-11-05T00:00:00Z","created_by":"worker-1"}],"ready_prs":[{"ticket":"T-1","pr":12,"head":"abc","at":"2026-11-05T00:00:00Z"}],"org_changes":[]}`
	var value NeedsYou
	if err := json.Unmarshal([]byte(want), &value); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("needs-you = %s; want %s", got, want)
	}
}
