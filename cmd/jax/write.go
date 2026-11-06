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
	"github.com/stilloo/jax/internal/store"
)

func executeCommand(name string, flags *flag.FlagSet, options []string, detail string, out, stderr io.Writer) int {
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	config, err := core.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	s, err := store.Open(cwd)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	defer s.Close()
	s.Clock = config.Clock()
	ctx := context.Background()
	factory := core.Factory{Store: s, Config: config}
	actor, err := core.ResolveActor(ctx, s, cwd, os.Getenv("JAX_AGENT"), config)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	if name == "pass" {
		allowed, violation := core.Allowed(actor, "pass", core.PermissionArgs{Timer: actor.Name == "timer"})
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
				fmt.Fprintln(stderr, err)
				return store.ExitCode(err)
			}
		}
		err := factory.Pass(ctx, flags.Lookup("rid").Value.String(), out)
		if err != nil {
			fmt.Fprintln(stderr, err)
		}
		return store.ExitCode(err)
	}
	if name == "ready" {
		number, _ := strconv.Atoi(flags.Arg(0))
		code, err := factory.Ready(ctx, actor, number, out, stderr)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return store.ExitCode(err)
		}
		return code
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
	pr, _ := strconv.Atoi(values["pr"])
	version, _ := strconv.Atoi(values["version"])
	args := core.RequestArgs{Claim: claim, PR: pr, Version: version, SHA: values["sha"], Question: flags.Arg(1), Urgent: values["urgent"] == "true", Options: options}
	request := store.Request{Actor: actor.Name, Command: name, RID: values["rid"], Detail: detail}
	isReq := strings.HasPrefix(name, "req ")
	if name == "assign" || isReq || name == "review" {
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
	result, err := s.Write(ctx, request, func(tx *store.Tx) (string, error) {
		permission := core.PermissionArgs{}
		if isReq {
			t, err := core.ReadTicket(tx, flags.Arg(0))
			if err != nil {
				return "", err
			}
			permission = core.PermissionArgs{Owner: t.Owner, CurrentClaim: t.Claim, Claim: claim}
		}
		// Answer and review check state-dependent permissions inside their rules.
		allowed, violation := true, false
		if name != "answer" && name != "review" {
			allowed, violation = core.Allowed(actor, name, permission)
		}
		if !allowed {
			return "", store.Rejected{Reason: "not allowed for " + actor.Name}
		}
		if violation {
			if err := tx.Violation("human command"); err != nil {
				return "", err
			}
		}
		spec := core.Spec{GitDir: s.RepoPath, Dir: filepath.Join(filepath.Dir(s.Path), "spec")}
		switch name {
		case "spec freeze":
			data, err := os.ReadFile(flags.Arg(0))
			if err != nil {
				return "", err
			}
			return spec.Freeze(tx, string(data))
		case "spec propose":
			data, err := os.ReadFile(values["patch"])
			if err != nil {
				return "", err
			}
			return spec.Propose(tx, flags.Arg(0), strings.Split(values["tickets"], ","), string(data))
		case "spec accept":
			return spec.Accept(tx, flags.Arg(0))
		case "spec reject":
			return spec.Reject(tx, flags.Arg(0), flags.Arg(1))
		case "ticket add":
			data, err := os.ReadFile(flags.Arg(0))
			if err != nil {
				return "", err
			}
			return factory.AddTickets(tx, data)
		case "review":
			data, err := os.ReadFile(values["file"])
			if err != nil {
				return "", err
			}
			version, _ := strconv.Atoi(values["spec-version"])
			round, _ := strconv.Atoi(values["round"])
			return factory.Review(tx, actor, flags.Arg(0), claim, version, round, values["head"], data)
		case "answer":
			return factory.Answer(tx, actor, flags.Arg(0), flags.Arg(1), values["why"], values["source"])
		case "assign":
			return factory.Assign(tx, flags.Arg(0), flags.Arg(1), base)
		default:
			return factory.Request(tx, strings.TrimPrefix(name, "req "), flags.Arg(0), args)
		}
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	if result.Replayed {
		fmt.Fprint(out, "already applied: ")
	}
	fmt.Fprintln(out, result.Result)
	for _, warning := range factory.AfterCommit(ctx, request, result.Effects) {
		fmt.Fprintln(stderr, "warning:", strings.Join(strings.Fields(warning.Error()), " "))
	}
	if result.Code == ExitRejected {
		return store.ExitCode(store.Rejected{Reason: strings.TrimPrefix(result.Result, "rejected:")})
	}
	return store.ExitCode(nil)
}
