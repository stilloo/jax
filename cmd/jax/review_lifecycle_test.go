package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewModeSwitchCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	path := filepath.Join(f.home, "config.toml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, []byte("[[agent]]\nname='claude-r'\nrole='reviewer'\nfamily='claude'\ncli=['agent']\n[[agent]]\nname='openai-r'\nrole='reviewer'\nfamily='openai'\ncli=['agent']\n")...)
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "up")
	f.run(t, "timer", 0, "pass")
	db := f.database(t)
	if got := cliValue(t, db, "SELECT count(*) FROM agent WHERE name IN ('claude-r','openai-r') AND handle IS NOT NULL"); got != "2" {
		t.Fatal(got)
	}
	if _, err := db.Exec(`INSERT INTO review_set(id,subject,idea,round,head_sha,per_family,requested_by,requested_at) VALUES('RS-1','spec:idea','idea',1,'head',1,'architect','now')`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("reviews='subprocess'\n"), config...), 0600); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, "", 3, "up"); !strings.Contains(got, "RS-1") {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM agent WHERE name IN ('claude-r','openai-r') AND handle IS NOT NULL"); got != "2" {
		t.Fatal("rejected up stopped reviewers", got)
	}
	f.run(t, "", 0, "review", "cancel", "RS-1")
	f.run(t, "", 0, "up")
	f.run(t, "timer", 0, "pass")
	if got := cliValue(t, db, "SELECT count(*) FROM agent WHERE name IN ('claude-r','openai-r') AND desired='stopped' AND handle IS NULL"); got != "2" {
		t.Fatal(got)
	}
	if got := f.run(t, "dispatcher", 3, "review", "request", "T-1", "--head", "head", "--round", "1"); !strings.Contains(got, "no reviewers configured") {
		t.Fatal(got)
	}
	if got := f.run(t, "claude-r", 0, "whoami"); !strings.Contains(got, "reviews: subprocess") {
		t.Fatal(got)
	}
}

func TestSpecReviewPreparationUsesAppliedModeCLI(t *testing.T) {
	for _, mode := range []string{"resident", "subprocess"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := specReviewCLI(t)
			db := f.database(t)
			if _, err := db.Exec("INSERT INTO kv(key,value) VALUES('review_mode',?)", mode); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(f.home, "config.toml")
			config, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			requested := "resident"
			if mode == "resident" {
				requested = "subprocess"
			}
			if err := os.WriteFile(path, append([]byte("reviews='"+requested+"'\n"), config...), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "resident" {
				f.run(t, "architect", 0, specReviewCLIArgs("HEAD")...)
				head := reviewGitCLI(t, f.repo, "rev-parse", "HEAD")
				if got := cliValue(t, db, "SELECT head_sha FROM review_set"); got != head {
					t.Fatalf("spec request was not prepared: %s want %s", got, head)
				}
			} else {
				reviewGitCLI(t, f.repo, "remote", "set-url", "origin", filepath.Join(f.repo, "absent-origin"))
				if got := f.run(t, "architect", 3, specReviewCLIArgs("HEAD")...); !strings.Contains(got, "no reviewers configured") {
					t.Fatal(got)
				}
			}
		})
	}
}
