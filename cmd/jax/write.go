package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/stilloo/jax/internal/core"
	"github.com/stilloo/jax/internal/store"
)

type writeAction struct {
	Request store.Request
	Prepare func(context.Context, *store.Store, core.Config, core.Actor) error
	Facts   func(*store.Tx) (core.PermissionArgs, error)
	Rule    func(*store.Tx, *store.Store, core.Config) (string, error)
}

func writeCommand(cwd string, action writeAction, out, stderr io.Writer) int {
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
	actor, err := core.ResolveActor(ctx, s, cwd, os.Getenv("JAX_AGENT"), config)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	request := action.Request
	request.Actor = actor.Name
	if action.Prepare != nil {
		replay := false
		if request.RID != "" {
			if err := s.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM log WHERE rid=?)", request.RID).Scan(&replay); err != nil {
				fmt.Fprintln(stderr, err)
				return store.ExitCode(err)
			}
		}
		if !replay {
			if err := action.Prepare(ctx, s, config, actor); err != nil {
				fmt.Fprintln(stderr, err)
				return store.ExitCode(err)
			}
		}
	}
	result, err := s.Write(ctx, request, func(tx *store.Tx) (string, error) {
		permission := core.PermissionArgs{}
		if action.Facts != nil {
			var err error
			permission, err = action.Facts(tx)
			if err != nil {
				return "", err
			}
		}
		allowed, violation := core.Allowed(actor, request.Command, permission)
		if !allowed {
			return "", store.Rejected{Reason: "not allowed for " + actor.Name}
		}
		if violation {
			if err := tx.Violation("human command"); err != nil {
				return "", err
			}
		}
		return action.Rule(tx, s, config)
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	if result.Replayed {
		fmt.Fprint(out, "already applied: ")
	}
	fmt.Fprintln(out, result.Result)
	factory := core.Factory{Store: s, Config: config, RepoDir: cwd}
	for _, warning := range factory.AfterCommit(ctx, request, result.Effects) {
		fmt.Fprintln(stderr, "warning:", strings.Join(strings.Fields(warning.Error()), " "))
	}
	if result.Code == ExitRejected {
		return store.ExitCode(store.Rejected{Reason: strings.TrimPrefix(result.Result, "rejected:")})
	}
	return store.ExitCode(nil)
}
func executeSpec(name string, flags *flag.FlagSet, detail string, out, stderr io.Writer) int {
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	return writeCommand(cwd, writeAction{Request: store.Request{Command: name, RID: flags.Lookup("rid").Value.String(), Detail: detail}, Rule: func(tx *store.Tx, s *store.Store, _ core.Config) (string, error) {
		spec := core.Spec{RepoDir: cwd, Dir: filepath.Join(filepath.Dir(s.Path), "spec")}
		switch name {
		case "spec freeze":
			text, err := os.ReadFile(flags.Arg(0))
			if err != nil {
				return "", err
			}
			return spec.Freeze(tx, string(text))
		case "spec propose":
			patch, err := os.ReadFile(flags.Lookup("patch").Value.String())
			if err != nil {
				return "", err
			}
			return spec.Propose(tx, flags.Arg(0), strings.Split(flags.Lookup("tickets").Value.String(), ","), string(patch))
		case "spec accept":
			return spec.Accept(tx, flags.Arg(0))
		default:
			return spec.Reject(tx, flags.Arg(0), flags.Arg(1))
		}
	}}, out, stderr)
}
