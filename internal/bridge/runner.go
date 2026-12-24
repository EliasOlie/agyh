package bridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
)

// Runner starts an agent headlessly for /new and /reply.
type Runner interface {
	Run(ctx context.Context, dir string, argv []string) (string, error)
}

// StreamRunner is an optional Runner extension that mirrors stdout/stderr to w
// while the command is still running (used by /tail and progress heartbeats).
type StreamRunner interface {
	RunStream(ctx context.Context, dir string, argv []string, w io.Writer) (string, error)
}

type runEnvKey struct{}

// withRunEnv adds environment variables for the runner started with ctx.
func withRunEnv(ctx context.Context, env []string) context.Context {
	return context.WithValue(ctx, runEnvKey{}, env)
}

func runEnv(ctx context.Context) []string {
	env, _ := ctx.Value(runEnvKey{}).([]string)
	return env
}

// ExecRunner runs argv directly (never through a shell).
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, dir string, argv []string) (string, error) {
	return ExecRunner{}.RunStream(ctx, dir, argv, nil)
}

func (ExecRunner) RunStream(ctx context.Context, dir string, argv []string, w io.Writer) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("empty runner command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "AGYH_HEADLESS=1", "AGYH_BRIDGE_RUN=1")
	cmd.Env = append(cmd.Env, runEnv(ctx)...)
	var out bytes.Buffer
	dst := io.Writer(&out)
	if w != nil {
		dst = io.MultiWriter(&out, w)
	}
	cmd.Stdout = dst
	cmd.Stderr = dst
	err := cmd.Run()
	return out.String(), err
}
