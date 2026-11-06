package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"time"

	"github.com/stilloo/jax/contract"
)

func Call(ctx context.Context, runtime, op string, req, resp any) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "jax-runtime-"+runtime, op)
	cmd.Stdin = bytes.NewReader(append(data, '\n'))
	cmd.WaitDelay = time.Second
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		var failure contract.ErrorResp
		if json.Unmarshal(out.Bytes(), &failure) == nil && failure.Error.Code != "" {
			return fmt.Errorf("%s: %s", failure.Error.Code, failure.Error.Message)
		}
		return fmt.Errorf("runtime %s %s: %w: %s", runtime, op, err, stderr.String())
	}
	if resp == nil {
		resp = new(json.RawMessage)
	}
	return json.Unmarshal(out.Bytes(), resp)
}
