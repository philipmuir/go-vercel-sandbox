// Command drive-fork writes to a drive, forks it, and changes the fork while
// a read-only snapshot of the source shows that the source is unaffected.
//
// Ported from the Python example sandbox_10_drive_fork.
package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"log"
	"strings"
	"time"

	sandbox "github.com/philipmuir/go-vercel-sandbox"
	"github.com/philipmuir/go-vercel-sandbox/examples/internal/teardown"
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
	suffix := strings.ToLower(rand.Text()[:12])

	source, err := sandbox.GetOrCreateDrive(ctx, sandbox.GetOrCreateDriveParams{Name: "go-drive-source-" + suffix})
	if err != nil {
		return err
	}
	defer teardown.Drive(ctx, source)

	first, err := sandbox.Create(ctx, sandbox.CreateParams{
		Region:  source.Info().Region,
		Mounts:  map[string]sandbox.Mount{"/data": source.Mount()},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, first)
	const file = "/data/message.txt"
	if err := write(ctx, first, file, "source version\n"); err != nil {
		return err
	}
	// Stopping the read-write session saves the source's data. A drive that
	// has never been written cannot be forked.
	if _, err := first.Stop(ctx); err != nil {
		return err
	}

	forked, err := source.Fork(ctx, "go-drive-fork-"+suffix)
	if err != nil {
		return err
	}
	defer teardown.Drive(ctx, forked)
	if forked.Info().ParentDriveID != source.Info().ID {
		return fmt.Errorf("fork's parent is %q, want %q", forked.Info().ParentDriveID, source.Info().ID)
	}

	// The fork is mounted read-write, next to a read-only snapshot of the
	// source it came from.
	second, err := sandbox.Create(ctx, sandbox.CreateParams{
		Region: forked.Info().Region,
		Mounts: map[string]sandbox.Mount{
			"/data":   forked.Mount(),
			"/source": source.SnapshotMount(),
		},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, second)

	if err := expect(ctx, second, file, "source version\n"); err != nil {
		return fmt.Errorf("the fork should start with the source's data: %w", err)
	}
	if err := write(ctx, second, file, "fork version\n"); err != nil {
		return err
	}
	if err := expect(ctx, second, "/source/message.txt", "source version\n"); err != nil {
		return fmt.Errorf("changing the fork should not change the source: %w", err)
	}
	fmt.Printf("forked %s as %s, root %s\n", source.Name(), forked.Name(), forked.Info().RootDriveID)
	return nil
}

// write writes a file as root, which owns a new drive.
func write(ctx context.Context, sb *sandbox.Sandbox, path, content string) error {
	root, err := sb.AsUser("root")
	if err != nil {
		return err
	}
	return root.WriteFiles(ctx, []sandbox.File{{Path: path, Content: []byte(content)}})
}

func expect(ctx context.Context, sb *sandbox.Sandbox, path, want string) error {
	got, err := sb.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: path})
	if err != nil {
		return err
	}
	if string(got) != want {
		return fmt.Errorf("%s holds %q, want %q", path, got, want)
	}
	return nil
}
