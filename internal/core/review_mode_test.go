package core

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

const reviewerPoolConfig = `[[agent]]
name='r'
role='reviewer'
family='openai'
[[agent]]
name='s'
role='reviewer'
family='claude'
`

func TestReviewModeConfig(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	for _, tc := range []struct {
		name, text, want string
		resident         bool
	}{
		{"absent without pool", "", "", false},
		{"absent with pool", reviewerPoolConfig, "", true},
		{"explicit subprocess", "reviews='subprocess'\n" + reviewerPoolConfig, "", false},
		{"explicit resident", "reviews='resident'\n" + reviewerPoolConfig, "", true},
		{"resident without pool", "reviews='resident'\n", "resident reviews needs reviewers", false},
		{"unknown mode", "reviews='other'\n", "invalid reviews", false},
		{"single family subprocess", "reviews='subprocess'\n[[agent]]\nname='r'\nrole='reviewer'\nfamily='openai'\n", "reviewers must cover at least two families", false},
		{"missing family subprocess", "reviews='subprocess'\n[[agent]]\nname='r'\nrole='reviewer'\n", "reviewer r needs a family", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			config, err := LoadConfig()
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("%v want %s", err, tc.want)
				}
				return
			}
			if err != nil || config.ResidentReviews() != tc.resident {
				t.Fatalf("resident=%v want %v: %v", config.ResidentReviews(), tc.resident, err)
			}
		})
	}
}
func TestSubprocessModeSkipsReviewerSpawnsAndReviews(t *testing.T) {
	f, dir := fakeFreezeRuntime(t, residentFactory(t))
	f.Config.Reviews = "subprocess"
	for i := range f.Config.Agents {
		f.Config.Agents[i].CLI = []string{"agent"}
	}
	control(t, f, Actor{"human", "human"}, "up", "", "")
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM agent WHERE name LIKE '%-r%' AND handle IS NOT NULL")
	requestSet(t, f, 1, 1, "head", 3)
	// A queued request from before a config edit is inert until resident mode returns.
	reviewExec(t, f, "INSERT INTO review_set(id,subject,idea,round,head_sha,per_family,requested_by,requested_at) VALUES('RS-1','spec:idea','idea',1,'head',1,'architect','now')")
	reviewExec(t, f, "INSERT INTO review_request(id,set_id,family) VALUES('RV-1','RS-1','claude')")
	reviewPass(t, f)
	wantState(t, f, "queued", "SELECT state FROM review_request")
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"claude-r1", "reviewer"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "reviews: subprocess") {
		t.Fatal(out.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), f.Store.Key+"-claude-r") || strings.Contains(string(data), f.Store.Key+"-openai-r") {
		t.Fatal("reviewer runtime operation in subprocess mode", string(data))
	}
}
func TestUpRefusesUnrecordedReviewSets(t *testing.T) {
	for _, state := range []string{"open", "complete"} {
		t.Run(state, func(t *testing.T) {
			f, _ := reviewerRuntime(t)
			requestSet(t, f, 1, 1, "head", 0)
			reviewExec(t, f, "UPDATE review_set SET state=?", state)
			f.Config.Reviews = "subprocess"
			result := ticketWrite(t, f, "human", "up", func(tx *store.Tx) (string, error) { return f.Control(tx, Actor{"human", "human"}, "up", "") }, 3)
			if !strings.Contains(result.Result, "RS-1") {
				t.Fatal(result)
			}
			wantState(t, f, "4", "SELECT count(*) FROM agent WHERE desired='running' AND name LIKE '%-r%'")
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='first_up_at'")
		})
	}
}
func TestUpStopsRunningReviewersInSubprocessMode(t *testing.T) {
	f, dir := reviewerRuntime(t)
	f.Config.Reviews = "subprocess"
	control(t, f, Actor{"human", "human"}, "up", "", "")
	wantState(t, f, "4", "SELECT count(*) FROM agent WHERE name LIKE '%-r%' AND desired='stopped' AND handle IS NULL")
	agentsPass(t, f)
	data, err := os.ReadFile(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), `"op":"spawn"`) != 5 || strings.Count(string(data), `"op":"stop"`) != 4 {
		t.Fatal(string(data))
	}
	f.Config.Reviews = "resident"
	control(t, f, Actor{"human", "human"}, "up", "", "")
	agentsPass(t, f)
	wantState(t, f, "4", "SELECT count(*) FROM agent WHERE name LIKE '%-r%' AND desired='running' AND handle IS NOT NULL")
}

func TestUpStopsRemovedReviewerPool(t *testing.T) {
	f, _ := reviewerRuntime(t)
	f.Config.Agents = nil
	control(t, f, Actor{"human", "human"}, "up", "", "")
	wantState(t, f, "4", "SELECT count(*) FROM agent WHERE name LIKE '%-r%' AND desired='stopped' AND handle IS NULL")
}
