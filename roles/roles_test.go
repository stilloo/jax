package roles

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func TestArchitectHandoverTicketsAndFreezeDoorbell(t *testing.T) {
	data, err := Files.ReadFile("architect.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		"Tickets: <each ticket id, title and dependencies; none for an empty dependency list>",
		"Prepare and validate `tickets.toml` as described in §9 before handover.",
		"Commit the completed design, reviews and `tickets.toml`",
		"Re-read `jax list` for free ids immediately before committing the file.",
		"When it says `spec v<n> frozen; tickets ... cut`, run no\n`ticket add`, and stop",
		"`spec v<n> frozen; cut tickets`, use the fallback in §9.",
		"If the answer quotes a `tickets.toml:` reason",
		"fix and validate the file, commit, push and hand over again",
		"If freeze is rejected with a reason starting with tickets.toml:, answer this item with \"revise: <reason>\"",
		"If freeze is refused because tickets are live or another cut is pending,\nthe human retries when the lineage is free. Leave the handover pending.",
		"neither `cut_pending` nor `restart_pending` is set for this agent",
	} {
		if !strings.Contains(string(data), rule) {
			t.Errorf("architect role missing %q", rule)
		}
	}
}

func TestEmbeddedRoleFiles(t *testing.T) {
	for _, path := range []string{"worker.md", "dispatcher.md", "architect.md", "reviewer.md", "previous/worker.md", "previous/dispatcher.md"} {
		t.Run(path, func(t *testing.T) {
			data, err := Files.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) == 0 {
				t.Fatal("empty role file")
			}
		})
	}
}

func TestPreviousRoleFilesMatchShippedDigests(t *testing.T) {
	for path, want := range map[string]string{
		"previous/worker.md":     "fe94246b94258e7d574e9e527ce5d8e648d1181d6885b1b7f08953538cca6ba9",
		"previous/dispatcher.md": "ebf8446a9efd96e6505bfd273ffe9865658d32b6611324b3bca97e859bd50a55",
	} {
		t.Run(path, func(t *testing.T) {
			data, err := Files.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != want {
				t.Fatalf("digest=%s want %s", got, want)
			}
		})
	}
}

func TestReviewerInstructions(t *testing.T) {
	data, err := Files.ReadFile("reviewer.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"jax whoami", "jax inbox", "assigned: none", "repo/", "read-only", "jax review show <id>", "Fetch", "whole head", "full finding", "never review only the fixes", "context as a cache", "request and the commit win", "none = true", "[[finding]]", "P0, P1, P2 or P3", "Never invent findings", "jax review post <id> --claim <n> --file <path>", "Never run `jax review`", "subagents"} {
		if !strings.Contains(string(data), rule) {
			t.Errorf("reviewer role missing %q", rule)
		}
	}
}
