// Command drive-workers seeds a base drive with starter files and gives a
// worker its own writable copy by forking it. The worker's writes stay on
// its fork, and the base drive keeps only the starter files.
//
// Ported from the TypeScript drive example in the Vercel Sandbox skill
// ("When to fork a sandbox or a drive").
package main

import (
	"context"
	"crypto/rand"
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
	suffix := strings.ToLower(rand.Text()[:12])

	base, err := sandbox.GetOrCreateDrive(ctx, sandbox.GetOrCreateDriveParams{Name: "go-agent-base-files-" + suffix})
	if err != nil {
		return err
	}
	defer teardown.Drive(ctx, base)

	fmt.Println("Seeding the base drive...")
	seed, err := workspace(ctx, base)
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, seed)
	if err := write(ctx, seed, "/workspace/README.md", "starter\n"); err != nil {
		return err
	}
	// Stopping saves what was written. The base drive has now been written
	// to and can be forked.
	if _, err := seed.Stop(ctx); err != nil {
		return err
	}

	// Fork the base drive again, under another name, for each further worker.
	fmt.Println("Forking the base drive for a worker...")
	workerDrive, err := base.Fork(ctx, "go-agent-worker-1-files-"+suffix)
	if err != nil {
		return err
	}
	defer teardown.Drive(ctx, workerDrive)

	worker, err := workspace(ctx, workerDrive)
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, worker)
	if err := write(ctx, worker, "/workspace/result.txt", "worker\n"); err != nil {
		return err
	}
	listing, err := list(ctx, worker)
	if err != nil {
		return err
	}
	fmt.Println("The worker's drive holds:", listing)
	if _, err := worker.Stop(ctx); err != nil {
		return err
	}

	// A read-only snapshot of the base shows it was not touched by the worker.
	check, err := sandbox.Create(ctx, sandbox.CreateParams{
		Region:  base.Info().Region,
		Mounts:  map[string]sandbox.Mount{"/workspace": base.SnapshotMount()},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, check)
	listing, err = list(ctx, check)
	if err != nil {
		return err
	}
	fmt.Println("The base drive still holds:", listing)
	return nil
}

// workspace starts a sandbox with drive mounted read-write at /workspace.
func workspace(ctx context.Context, drive *sandbox.Drive) (*sandbox.Sandbox, error) {
	return sandbox.Create(ctx, sandbox.CreateParams{
		Region:  drive.Info().Region,
		Mounts:  map[string]sandbox.Mount{"/workspace": drive.Mount()},
		Timeout: 2 * time.Minute,
	})
}

// write writes a file as root, which owns a new drive.
func write(ctx context.Context, sb *sandbox.Sandbox, path, content string) error {
	root, err := sb.AsUser("root")
	if err != nil {
		return err
	}
	return root.WriteFiles(ctx, []sandbox.File{{Path: path, Content: []byte(content)}})
}

// list names the files in /workspace, leaving out the filesystem's own
// lost+found directory.
func list(ctx context.Context, sb *sandbox.Sandbox) (string, error) {
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "ls", Args: []string{"/workspace"}})
	if err != nil {
		return "", err
	}
	out, err := res.Stdout(ctx)
	if err != nil {
		return "", err
	}
	var names []string
	for _, name := range strings.Fields(out) {
		if name != "lost+found" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", "), nil
}
