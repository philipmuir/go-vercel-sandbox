// Command sessions-and-resume shows how a persistent sandbox outlives its
// sessions: stopping it, fetching it without starting it, the automatic
// resume on the next operation, and a handle pinned to one session.
//
// Ported from the Python example sandbox_05_sessions_and_resume.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log"
	"strings"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
	"github.com/philipmuir/vercel-sandbox-go/examples/internal/teardown"
)

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	name := "go-sessions-" + strings.ToLower(rand.Text()[:12])
	sb, err := sandbox.Create(ctx, sandbox.CreateParams{
		Name:       name,
		Persistent: sandbox.PersistenceOn,
		Timeout:    2 * time.Minute,
		OnResume: func(ctx context.Context, sb *sandbox.Sandbox) error {
			fmt.Println("  (OnResume: the sandbox was started again)")
			return nil
		},
	})
	if err != nil {
		return err
	}
	// sb is reassigned below, so read it when the function returns.
	defer func() { teardown.Sandbox(ctx, sb) }()

	if err := sb.FS().WriteFile(ctx, "workspace/message.txt", []byte("hello from persistent storage\n"), 0); err != nil {
		return err
	}
	stopped := sb.Session().ID()
	if _, err := sb.Stop(ctx); err != nil {
		return err
	}

	// Fetching with Resume false is passive: it returns the stopped sandbox
	// without starting a new session.
	sb, err = sandbox.Get(ctx, sandbox.GetParams{Name: name, Resume: sandbox.Ptr(false)})
	if err != nil {
		return err
	}
	fmt.Printf("fetched %s: session %s is %s\n", name, sb.Session().ID(), sb.Session().Info().Status)

	// An operation on the Sandbox resumes it: the handle adopts the new
	// session and the command is retried against it.
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "cat", Args: []string{"workspace/message.txt"}})
	if err != nil {
		return err
	}
	out, _ := res.Stdout(ctx)
	fmt.Printf("resumed as %s (was %s): %s", sb.Session().ID(), stopped, out)

	// Session() pins operations to exactly this session. It never resumes.
	pinned := sb.Session()
	if _, err := pinned.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "true"}); err != nil {
		return err
	}
	if _, err := pinned.Stop(ctx); err != nil {
		return err
	}
	_, err = pinned.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "true"})
	var apiErr *sandbox.APIError
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("expected the stopped session to refuse the command, got %v", err)
	}
	fmt.Printf("pinned session %s refuses work once stopped (status %d)\n", pinned.ID(), apiErr.StatusCode)

	// The sandbox itself carries on: the next operation resumes it again.
	if err := sb.FS().WriteFile(ctx, "workspace/after.txt", []byte("replacement is active\n"), 0); err != nil {
		return err
	}
	fmt.Println("sandbox resumed again as", sb.Session().ID())
	return nil
}
