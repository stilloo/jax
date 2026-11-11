package runtime

import (
	"context"
	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/backend"
	"time"
)

var callTimeout = 30 * time.Second

func Call(ctx context.Context, runtime, op string, req, resp any) error {
	timeout := callTimeout
	if op == "wait" {
		if wait, ok := req.(contract.WaitReq); ok {
			timeout = time.Duration(wait.TimeoutS)*time.Second + 5*time.Second
		}
	}
	return backend.Call(ctx, backend.Resolve("jax-runtime-"+runtime), op, timeout, nil, req, resp)
}
