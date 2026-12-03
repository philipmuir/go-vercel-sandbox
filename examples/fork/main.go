// Command fork copies a configured sandbox and changes the copy without
// affecting the original.
//
// Ported from the Python example sandbox_07_fork.
package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"strings"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	cleanup := context.WithoutCancel(ctx)
	suffix := strings.ToLower(rand.Text()[:12])

	source, err := sandbox.Create(ctx, sandbox.CreateParams{
		Name:       "go-fork-source-" + suffix,
		Persistent: sandbox.PersistenceOn,
		Timeout:    2 * time.Minute,
		Env:        map[string]string{"INHERITED_MESSAGE": "hello from the source"},
		Tags:       map[string]string{"example": "fork-source"},
	})
	if err != nil {
		return err
	}
	defer source.Delete(cleanup, sandbox.DeleteParams{DeleteOrphanSnapshots: true})

	const file = "workspace/message.txt"
	if err := source.FS().WriteFile(ctx, file, []byte("source version\n"), 0); err != nil {
		return err
	}

	// A fork starts from the source's current snapshot. Taking one here
	// makes explicit which filesystem state is copied.
	snap, err := source.Snapshot(ctx, sandbox.SnapshotParams{})
	if err != nil {
		return err
	}

	// Settings left out, including the environment, are inherited from the
	// source. Settings passed here override the inherited ones.
	forked, err := sandbox.Fork(ctx, sandbox.ForkParams{
		SourceSandbox: source.Name(),
		CreateParams: sandbox.CreateParams{
			Name: "go-fork-child-" + suffix,
			Tags: map[string]string{"example": "fork-child"},
		},
	})
	if err != nil {
		return err
	}
	defer forked.Delete(cleanup, sandbox.DeleteParams{})

	copied, err := forked.FS().ReadFile(ctx, file)
	if err != nil {
		return err
	}
	fmt.Printf("the fork starts with the source's file: %q\n", copied)

	res, err := forked.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "sh", Args: []string{"-c", "echo $INHERITED_MESSAGE"}})
	if err != nil {
		return err
	}
	env, _ := res.Stdout(ctx)
	fmt.Print("the fork inherits the environment: ", env)

	// Changing the fork leaves the source alone.
	if err := forked.FS().WriteFile(ctx, file, []byte("fork version\n"), 0); err != nil {
		return err
	}
	original, err := source.FS().ReadFile(ctx, file) // resumes the source
	if err != nil {
		return err
	}
	fmt.Printf("after editing the fork, the source still has: %q\n", original)
	fmt.Printf("forked %s as %s from %s\n", source.Name(), forked.Name(), snap.ID())
	return nil
}
