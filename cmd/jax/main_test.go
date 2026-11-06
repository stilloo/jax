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
	{"spec freeze", []string{"spec", "freeze", "spec.md"}, nil},
	{"spec propose", []string{"spec", "propose", "--patch", "change.diff", "--tickets", "T-3,T-5", "reason"}, []string{"patch", "tickets"}},
	{"spec accept", []string{"spec", "accept", "N-1"}, nil},
	{"spec reject", []string{"spec", "reject", "N-1", "reason"}, nil},
	{"ticket add", []string{"ticket", "add", "tickets.toml"}, nil},
	{"assign", []string{"assign", "T-1", "worker-1"}, nil},
	{"req start", []string{"req", "start", "T-1", "--claim", "1"}, []string{"claim"}},
	{"req done", []string{"req", "done", "T-1", "--claim", "1", "--sha", "abc", "--pr", "12"}, []string{"claim", "sha", "pr"}},
	{"req needs-user", []string{"req", "needs-user", "T-1", "--claim", "1", "Which?", "--urgent", "--option", "A", "--option", "B"}, []string{"claim", "urgent", "option"}},
	{"req reread", []string{"req", "reread", "T-1", "--claim", "1", "--version", "2"}, []string{"claim", "version"}},
	{"pass", []string{"pass"}, nil},
	{"needs-you", []string{"needs-you", "--json"}, []string{"json"}},
	{"answer", []string{"answer", "N-1", "yes", "--why", "reason", "--source", "docs"}, []string{"why", "source"}},
	{"review", []string{"review", "T-1", "--claim", "1", "--spec-version", "2", "--head", "abc", "--round", "1", "--file", "review.toml"}, []string{"claim", "spec-version", "head", "round", "file"}},
	{"ready", []string{"ready", "12"}, nil},
	{"whoami", []string{"whoami"}, nil},
	{"list", []string{"list", "T-1"}, nil},
}

func TestCommandsRecognized(t *testing.T) {
	for _, tc := range commandCases {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := run(tc.args, &out, &stderr)
			if code != ExitUsage || stderr.String() != "not implemented: "+tc.name+"\n" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, &out, &stderr)
			}
		})
	}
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
		nil, {"unknown"}, {"spec"}, {"req", "blocked"}, {"whoami", "extra"},
		{"list", "T-1", "T-2"}, {"pass", "--unknown"}, {"assign", "T-1"},
		{"spec", "propose", "--patch", "p", "reason"},
		{"req", "start", "T-1"}, {"req", "start", "T-1", "--claim", "bad"},
		{"req", "done", "T-1", "--claim", "1", "--sha", "s"},
		{"req", "reread", "T-1", "--claim", "1"},
		{"review", "T-1", "--claim", "1"},
		{"spec", "propose", "--clarify"}, {"ticket", "add", "--replaces", "T-1"},
		{"answer", "N-1", "yes", "--rule", "T1"}, {"--rid"},
		{"req", "done", "T-1", "--claim", "1", "--pr", "12", "--sha"},
		{"spec", "freeze", "spec.md", "--rid"},
	}
	for _, args := range cases {
		var out, stderr bytes.Buffer
		if code := run(args, &out, &stderr); code != ExitUsage || !strings.Contains(stderr.String(), "Usage:") || strings.Contains(stderr.String(), "not implemented") {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, code, &out, &stderr)
		}
	}
}

func TestGlobalRequestID(t *testing.T) {
	for _, args := range [][]string{
		{"--rid", "request-1", "spec", "freeze", "spec.md"},
		{"spec", "--rid=request-1", "freeze", "spec.md"},
		{"spec", "freeze", "spec.md", "--rid", "request-1"},
	} {
		var out, stderr bytes.Buffer
		if code := run(args, &out, &stderr); code != ExitUsage || stderr.String() != "not implemented: spec freeze\n" {
			t.Errorf("%v: code=%d stderr=%q", args, code, &stderr)
		}
	}
}

func TestListWithoutTicket(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := run([]string{"list"}, &out, &stderr); code != ExitUsage || stderr.String() != "not implemented: list\n" {
		t.Fatalf("code=%d stderr=%q", code, &stderr)
	}
}
