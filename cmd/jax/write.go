package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/stilloo/jax/internal/core"
	"github.com/stilloo/jax/internal/forge"
	runtimebackend "github.com/stilloo/jax/internal/runtime"
	"github.com/stilloo/jax/internal/store"
)

func executeCommand(name string, flags *flag.FlagSet, options []string, detail string, out, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	if name == "forge check" && flags.Arg(0) == "github" && !forge.SafeCheckRepo(flags.Lookup("repo").Value.String()) {
		fmt.Fprintln(stderr, "github check requires --repo owner/name containing jax-forge-check")
		return 2
	}
	concierge, err := conciergeCommandGate(name, detail)
	if err != nil {
		return fail(err)
	}
	if name == "runtime check" {
		binary, err := os.Executable()
		if err != nil {
			return fail(err)
		}
		if err := runtimebackend.Check(context.Background(), flags.Arg(0), binary, out); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(err)
	}
	config, err := core.LoadConfig()
	if err != nil {
		return fail(err)
	}
	if name == "forge check" {
		if err := forge.Check(context.Background(), flags.Arg(0), flags.Lookup("repo").Value.String(), config.ForgeEnv, out); err != nil {
			return 1
		}
		return 0
	}
	openStore := store.Open
	if name == "peek" {
		openStore = store.OpenExisting
	}
	s, err := openStore(cwd)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	s.Clock = config.Clock()
	ctx := context.Background()
	factory := core.Factory{Store: s, Config: config}
	var actor core.Actor
	if concierge != nil {
		actor = *concierge
	} else {
		actor, err = core.ResolveActor(ctx, s, cwd, os.Getenv("JAX_AGENT"), config)
		if err != nil {
			return fail(err)
		}
	}
	if name == "auth" {
		err := factory.Auth(ctx, actor, flags.Arg(0), os.Stdin, out, stderr)
		if err != nil {
			return fail(err)
		}
		return 0
	}
	if name == "pass" {
		allowed, violation := core.Allowed(actor, "pass", core.PermissionArgs{})
		request := store.Request{Actor: actor.Name, Command: "pass", Detail: detail}
		if !allowed {
			request.RID = flags.Lookup("rid").Value.String()
			result, err := s.Write(ctx, request, func(*store.Tx) (string, error) { return "", store.Rejected{Reason: "not allowed for " + actor.Name} })
			if err != nil {
				fmt.Fprintln(stderr, err)
				return store.ExitCode(err)
			}
			fmt.Fprintln(out, result.Result)
			return result.Code
		}
		if violation {
			if err := s.Bookkeep(ctx, request, func(tx *store.Tx) error { return tx.Violation("human command") }); err != nil {
				return fail(err)
			}
		}
		err := factory.Pass(ctx, flags.Lookup("rid").Value.String(), out)
		if err != nil {
			fmt.Fprintln(stderr, err)
		}
		return store.ExitCode(err)
	}
	if name == "peek" {
		lines, _ := strconv.Atoi(flags.Lookup("lines").Value.String())
		if err := factory.Peek(ctx, actor, flags.Arg(0), lines, out); err != nil {
			return fail(err)
		}
		return 0
	}
	if name == "ready" {
		code, err := factory.Ready(ctx, actor, flags.Arg(0), out, stderr)
		if err != nil {
			return fail(err)
		}
		// A passing gate may let the pass merge a light-path ticket at once.
		if code == 0 {
			factory.KickPass()
		}
		return code
	}
	if name == "review show" {
		if err := factory.Permission(s.DB, actor, name, core.PermissionArgs{}); err != nil {
			return fail(err)
		}
		if err := factory.ShowReview(ctx, flags.Arg(0), out); err != nil {
			return fail(err)
		}
		return 0
	}
	if name == "needs-you" || name == "list" || name == "whoami" {
		err := factory.Read(ctx, actor, name, flags.Arg(0), name == "needs-you" && flags.Lookup("json").Value.String() == "true", out)
		if err != nil {
			fmt.Fprintln(stderr, err)
		}
		return store.ExitCode(err)
	}
	values := make(map[string]string)
	flags.VisitAll(func(f *flag.Flag) { values[f.Name] = f.Value.String() })
	claim, _ := strconv.Atoi(values["claim"])
	version, _ := strconv.Atoi(values["version"])
	args := core.RequestArgs{Claim: claim, Ref: values["ref"], Version: version, SHA: values["sha"], Question: flags.Arg(1), Urgent: values["urgent"] == "true", Options: options}
	request := store.Request{Actor: actor.Name, Command: name, RID: values["rid"], Detail: detail}
	isReq := strings.HasPrefix(name, "req ")
	if name == "assign" || name == "decide" || name == "review early" || isReq || name == "review" {
		request.Ticket = flags.Arg(0)
	}
	if isReq || name == "review" {
		request.Claim = claim
	}
	var base core.AssignmentBase
	if name == "assign" {
		base, err = factory.PrepareAssign(ctx, flags.Arg(0))
		base.Err = err
	}
	var reviewArgs core.ReviewRequestArgs
	var reviewErr error
	if name == "review request" {
		round, _ := strconv.Atoi(values["round"])
		k, _ := strconv.Atoi(values["per-family"])
		head := values["head"]
		if values["spec"] != "" {
			head = values["commit"]
		}
		reviewArgs = core.ReviewRequestArgs{Ticket: flags.Arg(0), SpecPath: values["spec"], Head: head, Round: round, PerFamily: k, Lenses: options}
		resident, err := factory.ResidentReviews(s.DB)
		if err != nil {
			return fail(err)
		}
		if allowed, _ := core.Allowed(actor, name, core.PermissionArgs{Source: reviewArgs.SpecPath}); allowed && resident {
			reviewArgs, reviewErr = factory.PrepareReviewRequest(ctx, reviewArgs)
		}
	}
	var early core.EarlyReviewBase
	if name == "review early" {
		resident, err := factory.ResidentReviews(s.DB)
		if err != nil {
			return fail(err)
		}
		if resident {
			early = factory.PrepareEarlyReview(ctx, flags.Arg(0))
		}
	}

	unlock, err := factory.LifecycleLock(ctx, name)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	var inbox string
	result, err := s.Write(ctx, request, func(tx *store.Tx) (string, error) {
		// State-dependent commands authorize inside their rules.
		allowed, violation := true, false
		if name != "decide" && name != "ack" && name != "answer" && name != "review" && !strings.HasPrefix(name, "review ") && !isReq && name != "up" && name != "down" && name != "stop" && name != "start" && name != "spec accept" {
			allowed, violation, err = factory.Allowed(tx, actor, name, core.PermissionArgs{})
			if err != nil {
				return "", err
			}
		}
		if !allowed {
			return "", store.Rejected{Reason: "not allowed for " + actor.Name}
		}
		if violation {
			if err := tx.Violation("human command"); err != nil {
				return "", err
			}
		}
		var data []byte
		if path, read := map[string]string{"spec freeze": flags.Arg(0), "ticket add": flags.Arg(0), "spec propose": values["patch"], "review": values["file"], "review post": values["file"]}[name]; read {
			if data, err = os.ReadFile(path); err != nil {
				return "", err
			}
		}
		spec := core.Spec{GitDir: s.RepoPath, Dir: filepath.Join(filepath.Dir(s.Path), "spec")}
		switch name {
		case "send":
			return factory.Send(tx, actor, flags.Arg(0), flags.Arg(1), core.SendArgs{Expect: values["expect"], ReplyTo: values["reply-to"], Ticket: values["ticket"], Urgent: values["urgent"] == "true"})
		case "inbox":
			var err error
			if values["all"] == "true" {
				inbox, err = factory.InboxAll(tx, actor)
			} else {
				inbox, err = factory.Inbox(tx, actor)
			}
			return "applied", err
		case "ask":
			return factory.Ask(tx, actor, flags.Arg(0), core.AskArgs{Urgent: values["urgent"] == "true", Options: options})
		case "taste promote":
			return factory.Taste(tx, actor, "promote", flags.Arg(0), flags.Arg(1))
		case "taste strike":
			return factory.Taste(tx, actor, "strike", "", flags.Arg(0))
		case "up", "down", "stop", "start":
			return factory.Control(tx, actor, name, flags.Arg(0))
		case "spec freeze":
			architects, err := factory.ArchitectHomes(tx)
			if err != nil {
				return "", err
			}
			path, err := filepath.Abs(flags.Arg(0))
			if err != nil {
				return "", err
			}
			return spec.Freeze(tx, string(data), core.FreezeArgs{Path: path, TicketsPath: values["tickets"], Architects: architects,
				ReadTickets: func() ([]byte, error) {
					data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "tickets.toml"))
					if os.IsNotExist(err) {
						return nil, nil
					}
					return data, err
				},
				Cut: func(tx *store.Tx, data []byte) (string, error) { return factory.AddTickets(tx, data) },
			})
		case "spec propose":
			var reopens []string
			if values["reopens"] != "" {
				reopens = strings.Split(values["reopens"], ",")
			}
			return spec.Propose(tx, flags.Arg(0), strings.Split(values["tickets"], ","), string(data), core.ProposalArgs{Clarify: values["clarify"] == "true", Reopens: reopens})
		case "spec accept":
			return factory.SpecAccept(tx, spec, actor, flags.Arg(0))
		case "spec reject":
			return factory.SpecReject(tx, spec, flags.Arg(0), flags.Arg(1))
		case "ticket add":
			return factory.AddTicketsAs(tx, actor, data, values["replaces"])
		case "review request":
			if reviewErr != nil {
				return "", reviewErr
			}
			return factory.RequestReview(tx, actor, reviewArgs)
		case "review early":
			return factory.EarlyReview(tx, actor, flags.Arg(0), values["family"], early)
		case "review post":
			return factory.PostReview(tx, actor, flags.Arg(0), claim, data)
		case "review waive":
			return factory.WaiveReview(tx, actor, flags.Arg(0), values["family"], values["reason"])
		case "review cancel":
			return factory.CancelReview(tx, actor, flags.Arg(0))
		case "review":
			version, _ := strconv.Atoi(values["spec-version"])
			round, _ := strconv.Atoi(values["round"])
			return factory.Review(tx, actor, flags.Arg(0), claim, version, round, values["head"], data)
		case "decide":
			return factory.Decide(tx, actor, flags.Arg(0), flags.Arg(1))
		case "ack":
			return factory.Ack(tx, actor, flags.Arg(0))
		case "answer":
			return factory.Answer(tx, actor, flags.Arg(0), flags.Arg(1), values["why"], values["source"], values["rule"])
		case "assign":
			return factory.AssignAs(tx, actor, flags.Arg(0), flags.Arg(1), base, values["reassign"] == "true")
		default:
			return factory.Request(tx, actor, strings.TrimPrefix(name, "req "), flags.Arg(0), args)
		}
	})
	if err != nil {
		return fail(err)
	}
	if name == "inbox" && !result.Replayed && result.Code == 0 {
		fmt.Fprint(out, inbox)
		return 0
	}
	if result.Replayed {
		fmt.Fprint(out, "already applied: ")
	}
	fmt.Fprintln(out, result.Result)
	// An applied change gets an early pass, so the next handoff need not wait
	// for the timer's interval. A replay changed nothing new.
	if result.Code == 0 && !result.Replayed {
		factory.KickPass()
	}
	warnings := factory.AfterCommit(ctx, request, result.Effects)
	if name == "up" && result.Code == 0 {
		warnings = append(warnings, factory.ReviewRoleWarnings()...)
	}
	for _, warning := range warnings {
		fmt.Fprintln(stderr, "warning:", strings.Join(strings.Fields(warning.Error()), " "))
	}
	return result.Code
}

// conciergeCommandGate runs before replay, preparation and lifecycle locks.
// Its actor is retained for allowed commands so later cwd resolution cannot
// replace the concierge's identity.
// Rejections have no request id: an id already used by another actor must not
// replay an authorized result or prevent the refusal from being recorded.
// The concierge boundary relies on session environment, not cwd; clearing both
// JAX_AGENT and JAX_KEY in the human's repository resolves as the human.
func conciergeCommandGate(command, detail string) (*core.Actor, error) {
	agent := os.Getenv("JAX_AGENT")
	managed := agent != "" || os.Getenv("JAX_KEY") != ""
	unresolved := func(err error) (*core.Actor, error) {
		if managed && command != "whoami" {
			return nil, store.Rejected{Reason: "cannot resolve managed agent: " + err.Error()}
		}
		return nil, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return unresolved(err)
	}
	home, err := store.Home()
	if err != nil {
		return unresolved(err)
	}
	for _, kind := range []string{"homes", "worktrees"} {
		rel := store.RelativeWithin(filepath.Join(home, kind), cwd)
		if rel != "" && rel != "." && len(strings.Split(rel, string(filepath.Separator))) >= 2 {
			managed = true
		}
	}
	config, err := core.LoadConfig()
	if err != nil {
		return unresolved(err)
	}
	s, err := store.OpenExisting(cwd)
	if err != nil {
		return unresolved(err)
	}
	defer s.Close()
	s.Clock = config.Clock()
	identityCwd, pinned := cwd, false
	for _, configured := range config.Agents {
		if configured.Name == agent && configured.Role == "concierge" {
			// Read the session's applied identity independently of another
			// agent's home or claim, then retain the concierge restriction.
			identityCwd, pinned = s.Home, true
			break
		}
	}
	actor, err := core.ResolveActor(context.Background(), s, identityCwd, agent, config)
	if err != nil {
		return unresolved(err)
	}
	if actor.Name == "" || actor.Role == "" {
		return unresolved(fmt.Errorf("unknown agent identity"))
	}
	if managed && actor.Role == "human" {
		return unresolved(fmt.Errorf("managed session resolved as the human"))
	}
	if pinned {
		actor = core.Actor{Name: agent, Role: "concierge"}
	}
	if actor.Role != "concierge" {
		return nil, nil
	}
	factory := core.Factory{Store: s, Config: config}
	for _, allowed := range []string{"whoami", "list", "needs-you", "peek", "review show", "send", "inbox"} {
		if command == allowed {
			return &actor, factory.Permission(s.DB, actor, command, core.PermissionArgs{})
		}
	}
	rejection := core.RefuseConcierge(actor)
	if err := s.Bookkeep(context.Background(), store.Request{Actor: actor.Name, Command: command}, func(tx *store.Tx) error {
		return tx.Log("request", rejection.Error(), detail)
	}); err != nil {
		return nil, err
	}
	return nil, rejection
}
