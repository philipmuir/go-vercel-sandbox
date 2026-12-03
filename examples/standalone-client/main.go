// Command standalone-client builds one Client and injects it into a
// service, instead of relying on the package-level functions and the
// environment. It also shows the two kinds of time limit.
//
// Ported from the Python example sandbox_08_standalone_client.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
	"github.com/philipmuir/vercel-sandbox-go/examples/internal/teardown"
)

// ScriptRunner is the kind of long-lived component an application wires up
// once. It depends on a client, not on global state.
type ScriptRunner struct {
	client *sandbox.Client
}

func (r *ScriptRunner) Run(ctx context.Context, script string) (string, error) {
	sb, err := r.client.Create(ctx, sandbox.CreateParams{Image: "vercel/sandbox/python:3.14", Timeout: time.Minute})
	if err != nil {
		return "", err
	}
	// Cleanup sits outside the command's deadline below.
	defer teardown.Sandbox(ctx, sb)

	// A context deadline bounds the whole call: retries, streaming, all of it.
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := sb.RunCommand(runCtx, sandbox.RunCommandParams{Cmd: "python", Args: []string{"-c", script}})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		stderr, _ := res.Stderr(ctx)
		return "", fmt.Errorf("script exited with status %d: %s", res.ExitCode, stderr)
	}
	return res.Stdout(ctx)
}

// loggingTransport logs every request the SDK makes, retries included. The
// SDK itself never logs.
type loggingTransport struct {
	next http.RoundTripper
	log  *slog.Logger
}

func (t loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		t.log.ErrorContext(req.Context(), "sandbox request failed", "method", req.Method, "path", req.URL.Path, "error", err)
		return nil, err
	}
	t.log.InfoContext(req.Context(), "sandbox request", "method", req.Method, "path", req.URL.Path,
		"status", resp.StatusCode, "duration", time.Since(start).Round(time.Millisecond))
	return resp, nil
}

func main() {
	flag.Parse()
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	// Construction does no network I/O, so it fits ordinary dependency
	// wiring. Credentials could equally come from configuration.
	client, err := sandbox.NewClient(sandbox.ClientOptions{
		Credentials: &sandbox.Credentials{
			Token:     os.Getenv("VERCEL_TOKEN"),
			TeamID:    os.Getenv("VERCEL_TEAM_ID"),
			ProjectID: os.Getenv("VERCEL_PROJECT_ID"),
		},
		HTTPClient: &http.Client{Transport: loggingTransport{http.DefaultTransport, logger}},
		// A per-attempt limit for ordinary requests. Streams are exempt.
		RequestTimeout: 2 * time.Minute,
	})
	if err != nil {
		log.Fatal(err)
	}

	runner := &ScriptRunner{client: client}
	out, err := runner.Run(context.Background(), "print('hello from a standalone client')")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(out)
}
