package runtime

import (
	"context"
	"github.com/stilloo/jax/internal/backend"
	"time"
)

func Call(ctx context.Context, runtime, op string, req, resp any) error {
	return backend.Call(ctx, "jax-runtime-"+runtime, op, 30*time.Second, nil, req, resp)
}
