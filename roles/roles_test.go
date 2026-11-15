package roles

import (
	"crypto/sha256"
	"fmt"
	"regexp"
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

// modeBranches retains the original subprocess text between explicit mode markers.
var modeBranches = regexp.MustCompile(`(?s)\*\*reviews: subprocess\*\*\n\n(.*?)\n\*\*reviews: resident\*\*\n\n(.*?)\n\*\*Both modes\*\*\n`)

func residentSections(t *testing.T, path string, count int) []string {
	t.Helper()
	data, err := Files.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	matches := modeBranches.FindAllStringSubmatch(string(data), -1)
	if len(matches) != count {
		t.Fatalf("%s has %d mode branches, want %d", path, len(matches), count)
	}
	var sections []string
	for _, match := range matches {
		sections = append(sections, match[2])
	}
	return sections
}

func requireInstructions(t *testing.T, text string, rules ...string) {
	t.Helper()
	for _, rule := range rules {
		if !strings.Contains(text, rule) {
			t.Errorf("resident instructions missing %q", rule)
		}
	}
}

func TestSubprocessInstructionsUnchanged(t *testing.T) {
	for path, want := range map[string][]string{
		"architect.md": {
			"ade131b57358dc1ce41b0d6471fe58296bd91f110a9887ad529b1c98610bdbec",
			"fd92041f7148225923c75c4d4e90c936f297c706e2ce5cfffb776651cb2716cd",
			"9bd926b6dce41de2472d1a8dcc9e33308024914a29c9b3a38bbe90983bfd6dbb",
		},
		"dispatcher.md": {"ec0f831c29e9bbca05eaf6429d2bb9d197d2acf8962cc3bdd675a8aca6317fc6"},
	} {
		t.Run(path, func(t *testing.T) {
			data, err := Files.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			branches := modeBranches.FindAllStringSubmatch(string(data), -1)
			if len(branches) != len(want) {
				t.Fatalf("subprocess branches=%d want %d", len(branches), len(want))
			}
			for i, branch := range branches {
				if got := fmt.Sprintf("%x", sha256.Sum256([]byte(branch[1]))); got != want[i] {
					t.Errorf("subprocess branch %d digest=%s want %s", i+1, got, want[i])
				}
			}
		})
	}
}

func TestArchitectResidentQuestionPanel(t *testing.T) {
	panel := residentSections(t, "architect.md", 3)[0]
	requireInstructions(t, panel,
		"Read `reviews: resident` from `jax whoami`", "Never start judge subprocesses\nor subagents",
		"Save the draft at\n`docs/design/<slug>/spec.md`", "push\n`jax/idea-<slug>` before requesting",
		"jax review request --spec docs/design/<slug>/spec.md --commit <sha> --round <n> --per-family 1 --lens questions",
		"all seven challenges", "questions with\nevidence and architectural consequences",
		"Requirements", "Gaps", "Ambiguity", "Feasibility", "Scope", "Stakeholders", "Collides-with-decisions",
		"review round <n> of spec:<slug> complete: RS-m", "jax review show RS-m", "Archive each posted verdict",
	)
}

func TestArchitectResidentDesignReview(t *testing.T) {
	design := residentSections(t, "architect.md", 3)[1]
	requireInstructions(t, design,
		"Read `reviews: resident` from `jax whoami`", "never start judge subprocesses or subagents",
		"Before each request,\ncommit the spec", "run `jax whoami`, and push the idea\nbranch `jax/idea-<slug>`",
		"jax review request --spec docs/design/<slug>/spec.md --commit <sha> --round <n> --per-family 1\n",
		"one increasing round sequence", "next unused round number", "Design rounds use no lens",
		"review round <n> of spec:<slug> complete: RS-m", "jax review show RS-m",
		"subject, round and reviewed commit", "reviews/round-<n>-<reviewer>.md",
		"reviewer, family and\nreviewed commit alongside the raw verdict", "full earlier\nfinding list and dispositions",
		"Before freeze, a cancelled set supplies no\nusable verdicts", "Never count an unposted or waived request as a clean verdict",
		"jax review request --spec docs/design/<slug>/spec.md --commit <sha> --round <n> --per-family 1 --lens recheck",
		"jax review request --spec docs/design/<slug>/spec.md --commit <sha> --round <n> --per-family 1 --lens seam",
		"wait for that round's complete doorbell\nonly while it is open", "wait for its complete doorbell only while it is\nopen",
		"union and dedupe", "verify every\nclaim directly", "Never decide by vote", "escalate an unresolved decision to the human with `jax ask`",
		"| P0 |", "| P1 |", "| P2 |", "| P3 |", "disposition table in the spec for each round",
		"Every non-incorporated finding needs a reason", "incorporation rate and the round-to-round trajectory",
		"Continue if P0 findings remain or the finding count increases", "at most three findings and no P0/P1 for two consecutive rounds",
		"zero findings for one round after at least three total rounds", "On the light path, run one round with one judge from each family",
		"a P0 finding needs one more round after\nits fix", "A P0/P1 mismatch returns the affected sections to focused review",
	)
}

func TestArchitectResidentSimplificationAndStress(t *testing.T) {
	full := residentSections(t, "architect.md", 3)[2]
	requireInstructions(t, full,
		"On the light path, skip the simplification, tightening and stress-test", "Read `reviews: resident` from `jax whoami`",
		"§6 push, request,\ncomplete-doorbell, show and archive flow", "never start judge subprocesses or\nsubagents",
		"jax review request --spec docs/design/<slug>/spec.md --commit <sha> --round <n> --per-family 1 --lens simplify",
		"jax review request --spec docs/design/<slug>/spec.md --commit <sha> --round <n> --per-family 1 --lens stress",
		"pushing the draft", "after pushing the resulting draft", "complete doorbell only while it is open, then show and archive each posted\nverdict as in §6",
		"D0: strong delete", "D1: likely delete", "D2: defensible keep", "Apply justified D0/D1 cuts", "Document D2 keeps",
		"Then tighten writing", "Do not change scope during a prose\npass", "probe rules of section 4", "recheck affected contracts",
		"Before handover, rerun the fit check", "no unresolved flags, open questions",
	)
}

func TestDispatcherResidentReviews(t *testing.T) {
	reviews := residentSections(t, "dispatcher.md", 1)[0]
	requireInstructions(t, reviews,
		"Read `reviews: resident` from `jax whoami`", "Never start\njudge subprocesses or subagents",
		"jax review request <T> --head <sha> --round <n> --per-family 1",
		"Start with round 1 for the current claim", "review round <n> of <T> complete: RS-m", "jax review show RS-m",
		"ticket, claim, head and spec version", "review round <n> of <T> cancelled: RS-m", "discard that set's\nverdicts",
		"Only an unrecorded round gets this doorbell", "next round `jax review` accepts for the ticket's current\nclaim, at its current head",
		"the same round after a resubmit, and round 1 after a reassignment", "If the ticket is not yet `done`, wait for its new completion",
		"recording a `continue` round n, request round n+1 once the worker resubmits",
		"A merge-main resubmit after an accepted round needs no new round",
		"Union the posted findings, verify each against the diff", "never\nmajority-vote", "P0 and P1 to `high`, P2 to `medium`, and P3 to `low`",
		"exactly the families of the set's posted requests", "never list a\nwaived family as posted", "Waivers do not bypass `jax ready`'s cross-family\ncheck",
		"jax review <T> --claim n --spec-version v --head S --round r --file F",
	)
}

func TestResidentReviewRecovery(t *testing.T) {
	for path, count := range map[string]int{"architect.md": 3, "dispatcher.md": 1} {
		for i, section := range residentSections(t, path, count) {
			t.Run(fmt.Sprintf("%s/%d", path, i+1), func(t *testing.T) {
				requireInstructions(t, section,
					"After every `jax review request`, including a replay, and on every\nsession start with a review in flight, run `jax review show RS-m`",
					"returned or saved set id", "If its state is `complete`, continue at once\nwithout waiting for the doorbell",
				)
			})
		}
	}
}

func TestArchitectResidentAfterFreeze(t *testing.T) {
	design := residentSections(t, "architect.md", 3)[1]
	requireInstructions(t, design,
		"After the spec is frozen, request no further spec\nreviews",
		"A cancelled spec doorbell after the freeze needs no action",
	)
}

func TestDispatcherResidentTerminalAndAcceptedResubmits(t *testing.T) {
	reviews := residentSections(t, "dispatcher.md", 1)[0]
	requireInstructions(t, reviews,
		"Run `jax list <T>`", "if its status is `merged` or `cancelled`, stop reviewing that ticket",
		"including when it was cancelled by `ticket add --replaces`",
		"After an accepted round n, a resubmit with changes beyond a\nmerge of `main` needs round n+1 at the new head",
	)
}

func TestDispatcherCarriesEarlierOpenFindings(t *testing.T) {
	data, err := Files.ReadFile("dispatcher.md")
	if err != nil {
		t.Fatal(err)
	}
	_, shared, ok := strings.Cut(string(data), "**Both modes**\n")
	if !ok {
		t.Fatal("missing shared review instructions")
	}
	requireInstructions(t, shared,
		"A later round lists every finding still open\nfrom earlier rounds with its existing id and new state",
		"`fixed` with\nevidence, `waived` with a reason, or still `open`",
		"Carry these findings even\nwhen every current reviewer posts `none = true`",
		"`families` alone, with no `[[finding]]` entries, only when there are no new\nfindings and no earlier finding is open",
	)
}

func TestResidentSectionsExcludeJudgeLaunches(t *testing.T) {
	for path, count := range map[string]int{"architect.md": 3, "dispatcher.md": 1} {
		for i, section := range residentSections(t, path, count) {
			t.Run(fmt.Sprintf("%s/%d", path, i+1), func(t *testing.T) {
				normalized := strings.ToLower(strings.Join(strings.Fields(section), " "))
				for _, command := range []string{"codex exec", "claude -p"} {
					if strings.Contains(normalized, command) {
						t.Errorf("resident section contains %q", command)
					}
				}
				// The explicit prohibition is the only permitted mention of subagents.
				normalized = strings.ReplaceAll(normalized, "never start judge subprocesses or subagents", "")
				if strings.Contains(normalized, "subagent") {
					t.Error("resident section contains subagent instructions")
				}
			})
		}
	}
}
