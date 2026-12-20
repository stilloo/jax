package main

import (
	"bytes"
	"strings"
	"testing"
)

var commandCases = []struct {
	name  string
	args  []string
	flags []string
}{
	{"auth", []string{"auth", "codex"}, nil},
	{"peek", []string{"peek", "worker-1"}, []string{"lines"}},
	{"send", []string{"send", "worker-1", "hi"}, []string{"expect", "reply-to", "ticket", "urgent"}},
	{"inbox", []string{"inbox"}, nil},
	{"taste promote", []string{"taste", "promote", "1", "T1"}, nil},
	{"taste strike", []string{"taste", "strike", "T1"}, nil},
	{"req blocked", []string{"req", "blocked", "T-1", "--claim", "1", "why"}, []string{"claim"}},
	{"spec freeze", []string{"spec", "freeze", "spec.md"}, []string{"tickets"}},
	{"spec propose", []string{"spec", "propose", "--patch", "change.diff", "--tickets", "T-3,T-5", "reason"}, []string{"patch", "tickets"}},
	{"spec accept", []string{"spec", "accept", "N-1"}, nil},
	{"spec reject", []string{"spec", "reject", "N-1", "reason"}, nil},
	{"ticket add", []string{"ticket", "add", "tickets.toml"}, nil},
	{"assign", []string{"assign", "T-1", "worker-1"}, nil},
	{"req start", []string{"req", "start", "T-1", "--claim", "1"}, []string{"claim"}},
	{"req done", []string{"req", "done", "T-1", "--claim", "1", "--sha", "abc", "--ref", "12"}, []string{"claim", "sha", "ref"}},
	{"req needs-user", []string{"req", "needs-user", "T-1", "--claim", "1", "Which?", "--urgent", "--option", "A", "--option", "B"}, []string{"claim", "urgent", "option"}},
	{"req reread", []string{"req", "reread", "T-1", "--claim", "1", "--version", "2"}, []string{"claim", "version"}},
	{"pass", []string{"pass"}, nil},
	{"needs-you", []string{"needs-you", "--json"}, []string{"json"}},
	{"decide", []string{"decide", "T-1", "Use a map"}, nil},
	{"ack", []string{"ack", "all"}, nil},
	{"answer", []string{"answer", "N-1", "yes", "--why", "reason", "--source", "docs"}, []string{"why", "source"}},
	{"review early", []string{"review", "early", "T-1"}, []string{"family"}},
	{"review", []string{"review", "T-1", "--claim", "1", "--spec-version", "2", "--head", "abc", "--round", "1", "--file", "review.toml"}, []string{"claim", "spec-version", "head", "round", "file"}},
	{"runtime check", []string{"runtime", "check", "probe"}, nil},
	{"forge check", []string{"forge", "check", "git"}, []string{"repo"}},
	{"ready", []string{"ready", "T-1"}, nil},
	{"whoami", []string{"whoami"}, nil},
	{"list", []string{"list", "T-1"}, nil},
}

func TestHelp(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := run([]string{"--help"}, &out, &stderr); code != ExitApplied {
		t.Fatalf("help code = %d: %s", code, &stderr)
	}
	for _, tc := range commandCases {
		if !strings.Contains(out.String(), "  "+tc.name) {
			t.Errorf("root help missing %s", tc.name)
		}
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			args := append(strings.Fields(tc.name), "--help")
			if code := run(args, &out, &stderr); code != ExitApplied {
				t.Fatalf("help code=%d: %s", code, &stderr)
			}
			for _, name := range tc.flags {
				if !strings.Contains(out.String(), "-"+name) {
					t.Errorf("help missing flag %s: %s", name, &out)
				}
			}
		})
	}
}

func TestWrongUsage(t *testing.T) {
	cases := [][]string{
		nil, {"unknown"}, {"runtime"}, {"runtime", "check"}, {"runtime", "check", "probe", "--rid", "x"}, {"forge", "check", "git", "."}, {"forge", "check", "git", "--repo", "owner/jax-forge-check"}, {"req", "done", "T-1", "--claim", "1", "--sha", "abc", "--pr", "17"}, {"ready", "T-1", "--rid", "x"}, {"--rid", "x", "ready", "T-1"}, {"ready", "bad/id"}, {"spec"}, {"req", "blocked"}, {"whoami", "extra"},
		{"list", "T-1", "T-2"}, {"pass", "--unknown"}, {"assign", "T-1"},
		{"spec", "propose", "--patch", "p", "reason"},
		{"req", "start", "T-1"}, {"req", "start", "T-1", "--claim", "bad"},
		{"req", "done", "T-1", "--claim", "1", "--sha", "s"},
		{"req", "reread", "T-1", "--claim", "1"},
		{"review", "T-1", "--claim", "1"},
		{"spec", "propose", "--clarify"}, {"ticket", "add", "--replaces", "T-1"},
		{"answer", "N-1", "yes", "--rule"}, {"--rid"},
		{"req", "done", "T-1", "--claim", "1", "--ref", "12", "--sha"},
		{"spec", "freeze", "spec.md", "--rid"},
	}
	for _, args := range cases {
		var out, stderr bytes.Buffer
		if code := run(args, &out, &stderr); code != ExitUsage || !strings.Contains(stderr.String(), "Usage:") || strings.Contains(stderr.String(), "not implemented") {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, code, &out, &stderr)
		}
	}
}
