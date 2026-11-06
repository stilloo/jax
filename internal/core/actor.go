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
	actor := func(name string) (Actor, bool) {
		for _, agent := range config.Agents {
			if agent.Name == name {
				return Actor{name, agent.Role}, true
			}
		}
		return Actor{name, ""}, false
	}
	below := func(root string) string {
		root, err := filepath.EvalSymlinks(root)
		if err != nil {
			return ""
		}
		rel, err := filepath.Rel(root, cwd)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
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
		found, _ := actor(owner)
		return found, nil
	}
	if name := below(filepath.Join(s.Home, "homes", s.Key)); name != "" {
		found, _ := actor(name)
		return found, nil
	}
	if env == "timer" {
		return Actor{"timer", "timer"}, nil
	}
	if found, exists := actor(env); env != "" && exists {
		return found, nil
	}
	return Actor{"human/terminal", "human"}, nil
}

type PermissionArgs struct {
	Owner, TicketStatus, ItemKind, Source, Rule                      string
	Claim, CurrentClaim                                              int
	Clarification, ReviewNeedsHuman, HumanWaiverOnly, FirstUp, Timer bool
}
type permission struct {
	roles          string
	humanViolation bool
}

var permissions = map[string]permission{
	"spec freeze": {"human", false}, "spec reject": {"human", false}, "spec accept": {"human dispatcher", false},
	"spec propose": {"human dispatcher agent", false}, "ticket add": {"human dispatcher", true}, "assign": {"human dispatcher pass", true},
	"req start": {"agent", false}, "req done": {"agent", false}, "req needs-user": {"agent", false}, "req reread": {"agent", false},
	"answer": {"human dispatcher", false}, "review": {"human dispatcher", true}, "pass": {"human timer pass", true},
	"stop": {"human", false}, "start": {"human", true}, "up": {"human", true}, "down": {"human", true},
	"needs-you": {"human dispatcher agent timer pass", false}, "list": {"human dispatcher agent timer pass", false},
	"whoami": {"human dispatcher agent timer pass", false}, "ready": {"human dispatcher agent timer pass", false},
}

func Allowed(actor Actor, command string, args PermissionArgs) (ok, violation bool) {
	role := actor.Role
	if role != "human" && role != "dispatcher" && role != "pass" && role != "timer" {
		role = "agent"
	}
	p, exists := permissions[command]
	if actor.Name == "" || !exists || !strings.Contains(" "+p.roles+" ", " "+role+" ") {
		return false, false
	}
	switch {
	case command == "spec accept" && actor.Role == "dispatcher":
		ok = args.Clarification
	case command == "assign" && actor.Role == "pass":
		ok = args.TicketStatus == "open"
	case strings.HasPrefix(command, "req "):
		ok = actor.Name == args.Owner && args.Claim == args.CurrentClaim
	case command == "answer":
		ok = args.ItemKind != "proposal" && (args.ItemKind != "clarified" || actor.Role == "human")
		if args.ItemKind == "question" && actor.Role == "dispatcher" {
			ok = args.Source != "" || args.Rule != ""
		}
	case command == "review" && actor.Role == "dispatcher":
		ok = !args.ReviewNeedsHuman && !args.HumanWaiverOnly
	case command == "pass" && actor.Role == "pass":
		ok = args.Timer
	default:
		ok = true
	}
	violation = ok && actor.Role == "human" && p.humanViolation
	if command == "review" && args.HumanWaiverOnly || command == "up" && args.FirstUp {
		violation = false
	}
	return ok, violation
}
