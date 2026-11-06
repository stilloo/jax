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

func writeCommand(cwd string, request store.Request, facts func(*store.Tx) (core.PermissionArgs, error), rule func(*store.Tx, *store.Store) (string, error), out, stderr io.Writer) int {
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
	request.Actor = actor.Name
	result, err := s.Write(ctx, request, func(tx *store.Tx) (string, error) {
		permission := core.PermissionArgs{}
		if facts != nil {
			var err error
			permission, err = facts(tx)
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
		return rule(tx, s)
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	if result.Replayed {
		fmt.Fprint(out, "already applied: ")
	}
	fmt.Fprintln(out, result.Result)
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
	return writeCommand(cwd, store.Request{Command: name, RID: flags.Lookup("rid").Value.String(), Detail: detail}, nil, func(tx *store.Tx, s *store.Store) (string, error) {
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
	}, out, stderr)
}
