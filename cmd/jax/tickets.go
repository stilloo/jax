package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/stilloo/jax/internal/core"
	"github.com/stilloo/jax/internal/store"
)

func executeFactory(name string, flags *flag.FlagSet, options []string, detail string, out, stderr io.Writer) int {
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return store.ExitCode(err)
	}
	request := store.Request{Command: name, RID: flags.Lookup("rid").Value.String(), Detail: detail}
	action := writeAction{Request: request}
	integer := func(name string) int {
		value := flags.Lookup(name)
		if value == nil {
			return 0
		}
		n, _ := strconv.Atoi(value.Value.String())
		return n
	}
	text := func(name string) string {
		value := flags.Lookup(name)
		if value == nil {
			return ""
		}
		return value.Value.String()
	}
	var base core.AssignmentBase
	if name != "ticket add" {
		action.Request.Ticket = flags.Arg(0)
	}
	if strings.HasPrefix(name, "req ") {
		action.Request.Claim = integer("claim")
		action.Facts = func(tx *store.Tx) (core.PermissionArgs, error) {
			t, err := core.ReadTicket(tx, flags.Arg(0))
			return core.PermissionArgs{Owner: t.Owner, CurrentClaim: t.Claim, Claim: integer("claim")}, err
		}
	}
	if name == "assign" {
		action.Prepare = func(ctx context.Context, s *store.Store, config core.Config, actor core.Actor) error {
			if actor.Role != "human" && actor.Role != "dispatcher" {
				return nil
			}
			var err error
			base, err = (core.Factory{Store: s, Config: config, RepoDir: cwd}).PrepareAssign(ctx, flags.Arg(0), flags.Arg(1))
			return err
		}
	}
	action.Rule = func(tx *store.Tx, s *store.Store, config core.Config) (string, error) {
		factory := core.Factory{Store: s, Config: config, RepoDir: cwd}
		switch name {
		case "ticket add":
			data, err := os.ReadFile(flags.Arg(0))
			if err != nil {
				return "", err
			}
			return factory.AddTickets(tx, data)
		case "assign":
			return factory.Assign(tx, flags.Arg(0), flags.Arg(1), base)
		default:
			return factory.Request(tx, strings.TrimPrefix(name, "req "), flags.Arg(0), core.RequestArgs{Claim: integer("claim"), PR: integer("pr"), Version: integer("version"), SHA: text("sha"), Question: flags.Arg(1), Urgent: text("urgent") == "true", Options: options})
		}
	}
	return writeCommand(cwd, action, out, stderr)
}
