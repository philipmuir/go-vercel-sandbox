// Command basics creates a sandbox, writes a file into it, runs a command
// and prints its output, then stops the sandbox.
//
// It needs live credentials: either VERCEL_OIDC_TOKEN (from `vercel link`
// then `vercel env pull`), or VERCEL_TOKEN with VERCEL_TEAM_ID and
// VERCEL_PROJECT_ID.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	sb, err := sandbox.Create(ctx, sandbox.CreateParams{
		Image:   "vercel/sandbox/node:24",
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	// Stop the sandbox even if the context above has expired.
	defer func() {
		stopCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer stop()
		if _, err := sb.Stop(stopCtx); err != nil {
			log.Printf("stop: %v", err)
		}
	}()
	fmt.Println("sandbox:", sb.Name())

	err = sb.WriteFiles(ctx, []sandbox.File{
		{Path: "hello.js", Content: []byte(`console.log("hello from", process.version)`)},
	})
	if err != nil {
		return fmt.Errorf("write files: %w", err)
	}

	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
		Cmd:    "node",
		Args:   []string{"hello.js"},
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	})
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("node exited with status %d", res.ExitCode)
	}

	entries, err := sb.FS().ReadDir(ctx, ".")
	if err != nil {
		return fmt.Errorf("read dir: %w", err)
	}
	for _, e := range entries {
		fmt.Println("file:", e.Name())
	}
	return nil
}
