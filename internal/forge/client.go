// Package forge calls landing and check backends without exposing their transport to the core.
package forge

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/backend"
)

var callTimeout = 30 * time.Second

func Call(ctx context.Context, name string, env map[string]string, op string, req, resp any) error {
	if name == "" {
		name = "git"
	}
	err := backend.Call(ctx, backend.Resolve("jax-forge-"+name), op, callTimeout, env, req, resp)
	if op == "verdict" {
		return err
	}
	switch result := resp.(type) {
	case *contract.ForgeLandedResp:
		if err == nil && !slices.Contains([]string{"open", "landed", "closed", "unknown"}, result.State) {
			err = fmt.Errorf("invalid landed state %q", result.State)
		}
		if err != nil {
			*result = contract.ForgeLandedResp{State: "unknown", Detail: err.Error()}
		}
	case *contract.ForgeChecksResp:
		if err == nil && !slices.Contains([]string{"green", "red", "pending", "unknown"}, result.State) {
			err = fmt.Errorf("invalid checks state %q", result.State)
		}
		if err != nil {
			*result = contract.ForgeChecksResp{State: "unknown", Detail: err.Error()}
		}
	case *contract.ForgeMergeResp:
		if err == nil && !slices.Contains([]string{"merged", "refused", "unknown"}, result.State) {
			err = fmt.Errorf("invalid merge state %q", result.State)
		}
		if err != nil {
			*result = contract.ForgeMergeResp{State: "unknown", Detail: err.Error()}
		}
	default:
		return err
	}
	return nil
}
