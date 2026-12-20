package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/stilloo/jax/internal/store"
)

type Actor struct{ Name, Role string }

func ResolveActor(ctx context.Context, s *store.Store, cwd, env string, config Config) (Actor, error) {
	cwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return Actor{}, err
	}
	actor := func(name string) (Actor, bool, error) {
		a, ok := config.Agent(name)
		a, err := appliedConfig(s.DB, a)
		return Actor{a.Name, a.Role}, ok, err
	}
	below := func(root string) string {
		rel := store.RelativeWithin(root, cwd)
		if rel == "" || rel == "." {
			return ""
		}
		return strings.Split(rel, string(filepath.Separator))[0]
	}
	if claimDir := below(filepath.Join(s.Home, "worktrees", s.Key)); claimDir != "" {
		separator := strings.LastIndex(claimDir, "-c")
		if separator < 0 {
			return Actor{}, fmt.Errorf("invalid claim worktree: %s", claimDir)
		}
		ticket, claimText := claimDir[:separator], claimDir[separator+2:]
		claim, err := strconv.Atoi(claimText)
		if err != nil {
			return Actor{}, fmt.Errorf("invalid claim worktree: %s", claimDir)
		}
		var owner string
		if err := s.DB.QueryRowContext(ctx, "SELECT owner FROM assignment WHERE ticket=? AND claim=?", ticket, claim).Scan(&owner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Actor{}, store.NotFound{What: claimDir}
			}
			return Actor{}, err
		}
		found, _, err := actor(owner)
		return found, err
	}
	if name := below(filepath.Join(s.Home, "homes", s.Key)); name != "" {
		found, _, err := actor(name)
		return found, err
	}
	if env == "timer" {
		return Actor{"timer", "timer"}, nil
	}
	if found, exists, err := actor(env); env != "" && exists {
		return found, err
	}
	return Actor{"human/terminal", "human"}, nil
}

type PermissionArgs struct {
	Owner, TicketStatus, ItemKind, Source, Rule          string
	Claim, CurrentClaim                                  int
	ReviewNeedsHuman, HumanWaiverOnly, Clarification     bool
	DeadOwnerDue, SchedulerActive, ConciergeActive, Pool bool
}
type permission struct {
	roles          string
	humanViolation bool
}

var permissions = map[string]permission{
	"auth":           {"human", false},
	"review request": {"human dispatcher architect", true}, "review post": {"reviewer", false}, "review show": {"human dispatcher agent timer pass scheduler concierge", false}, "review cancel": {"human architect", false}, "review waive": {"human", false},
	"taste promote": {"human dispatcher", false}, "taste strike": {"human", false}, "req blocked": {"agent", false},
	"peek": {"human dispatcher scheduler concierge", false}, "send": {"human dispatcher agent scheduler concierge", false}, "inbox": {"human dispatcher agent timer pass scheduler concierge", false},
	"up": {"human", true}, "down": {"human", true}, "stop": {"human scheduler", true}, "start": {"human scheduler", true},
	"spec freeze": {"human", false}, "spec reject": {"human", false}, "spec accept": {"human dispatcher", false},
	"spec propose": {"human dispatcher agent", false}, "ticket add": {"human dispatcher architect scheduler", true}, "assign": {"human dispatcher pass scheduler", true},
	"req start": {"agent", false}, "req done": {"agent", false}, "req needs-user": {"agent", false}, "req reread": {"agent", false},
	"review early": {"worker scheduler", false},
	"decide":       {"dispatcher scheduler worker", false}, "ack": {"human", false},
	"answer": {"human dispatcher", false}, "ask": {"architect", false}, "review": {"human dispatcher", true}, "pass": {"human timer", true},
}

func Allowed(actor Actor, command string, args PermissionArgs) (ok, violation bool) {
	class := actor.Role
	if class != "human" && class != "dispatcher" && class != "pass" && class != "timer" && class != "scheduler" && class != "concierge" {
		class = "agent"
	}
	if class == "scheduler" && !args.SchedulerActive {
		return false, false
	}
	if class == "concierge" && !args.ConciergeActive {
		return false, false
	}
	if command == "whoami" || command == "list" || command == "needs-you" {
		return actor.Name != "", false
	}
	p, exists := permissions[command]
	listed := func(role string) bool { return strings.Contains(" "+p.roles+" ", " "+role+" ") }
	if actor.Name == "" || !exists || !listed(class) && !listed(actor.Role) {
		return false, false
	}
	switch {
	case command == "review request" && actor.Role != "human":
		ok = actor.Role == "architect" && args.Source != "" || actor.Role == "dispatcher" && args.Source == ""
	case command == "review cancel" && actor.Role == "architect":
		ok = actor.Name == args.Owner && strings.HasPrefix(args.Source, "spec:")
	case command == "spec accept" && actor.Role == "dispatcher":
		ok = args.Clarification
	case command == "assign" && actor.Role == "pass":
		ok = args.TicketStatus == "open" || args.DeadOwnerDue
	case strings.HasPrefix(command, "req "):
		ok = actor.Name == args.Owner && args.Claim == args.CurrentClaim
	case (command == "decide" || command == "review early") && actor.Role == "worker":
		ok = actor.Name == args.Owner
	case (command == "start" || command == "stop") && actor.Role == "scheduler":
		ok = args.Pool
	case command == "answer":
		ok = args.ItemKind != "proposal" && args.ItemKind != "tickets" && args.ItemKind != "added" && (args.ItemKind != "decision" || actor.Role == "human") && (args.ItemKind != "scheduler" || actor.Role == "human") && (args.ItemKind != "clarified" || actor.Role == "human")
		if args.ItemKind == "question" && actor.Role == "dispatcher" {
			ok = args.Source != "" || args.Rule != ""
		}
	case command == "review" && actor.Role == "dispatcher":
		ok = !args.ReviewNeedsHuman && !args.HumanWaiverOnly
	default:
		ok = true
	}
	violation = ok && actor.Role == "human" && p.humanViolation
	return ok, violation && !(command == "review" && args.HumanWaiverOnly)
}
