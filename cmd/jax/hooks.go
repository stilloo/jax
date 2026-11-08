package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/stilloo/jax/internal/core"
)

func hookCommand(args []string, in io.Reader, stderr io.Writer) int {
	var err error
	if len(args) != 1 {
		err = fmt.Errorf("usage: jax __hook <event>")
	} else {
		var cwd string
		cwd, err = os.Getwd()
		if err == nil {
			err = core.Hook(context.Background(), cwd, os.Getenv("JAX_AGENT"), args[0], in)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
	}
	return 0
}
