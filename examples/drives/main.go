// Command drives creates a drive, lists the project's drives, mounts the
// drive in a sandbox and writes to it, then reads the file back from a second
// sandbox that mounts a read-only snapshot of the drive.
//
// Ported from the usage examples in the TypeScript @vercel/drives README:
// get or create, get, list, and mounting a drive or its snapshot in a sandbox.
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
	name := "go-drive-" + strings.ToLower(rand.Text()[:12])

	// The region and the maximum size are fixed when the drive is created.
	// Storage is billed on the data held, not on the maximum.
	drive, err := sandbox.GetOrCreateDrive(ctx, sandbox.GetOrCreateDriveParams{
		Name:         name,
		Region:       sandbox.DefaultRegion,
		MaxSizeBytes: 1 << 30, // 1 GiB
	})
	if err != nil {
		return err
	}
	defer teardown.Drive(ctx, drive)
	info := drive.Info()
	fmt.Printf("Drive %s (%s) in %s, up to %d MiB\n", info.Name, info.ID, info.Region, info.MaxSizeBytes>>20)

	// GetDrive fetches an existing drive and fails if there is none.
	if _, err := sandbox.GetDrive(ctx, name); err != nil {
		return err
	}

	fmt.Println("Drives in this project, by name:")
	page, err := sandbox.ListDrives(ctx, sandbox.ListDrivesParams{Limit: 20, SortBy: "name", SortOrder: sandbox.SortAscending})
	if err != nil {
		return err
	}
	for d, err := range page.All(ctx) {
		if err != nil {
			return err
		}
		fmt.Printf("- %s  %s\n", d.Name, d.ID)
	}

	// The sandbox must run in the drive's region. Mount paths are absolute
	// and must not overlap.
	fmt.Println("Mounting the drive at /data and writing to it...")
	writer, err := sandbox.Create(ctx, sandbox.CreateParams{
		Region:  drive.Info().Region,
		Mounts:  map[string]sandbox.Mount{"/data": drive.Mount()},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, writer)
	// A new drive belongs to root, so the sandbox's default user needs to be
	// given the directory before it can write there.
	if err := own(ctx, writer, "/data"); err != nil {
		return err
	}
	err = writer.WriteFiles(ctx, []sandbox.File{{Path: "/data/message.txt", Content: []byte("kept on the drive\n")}})
	if err != nil {
		return err
	}
	// Only one sandbox at a time can mount a drive read-write, and what it
	// wrote is saved when it stops.
	if _, err := writer.Stop(ctx); err != nil {
		return err
	}

	// A snapshot mount is a read-only copy of the drive's saved data, taken
	// when the sandbox starts. Any number of sandboxes can mount one.
	fmt.Println("Mounting a read-only snapshot of the drive in a second sandbox...")
	reader, err := sandbox.Create(ctx, sandbox.CreateParams{
		Region:  drive.Info().Region,
		Mounts:  map[string]sandbox.Mount{"/data": drive.SnapshotMount()},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, reader)
	data, err := reader.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: "/data/message.txt"})
	if err != nil {
		return err
	}
	fmt.Print("Read back in the second sandbox: ", string(data))
	return nil
}

// own gives dir to the user that the sandbox's commands and file writes run
// as.
func own(ctx context.Context, sb *sandbox.Sandbox, dir string) error {
	user, err := sb.DefaultUser(ctx)
	if err != nil {
		return err
	}
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "chown", Args: []string{user.Username + ":" + user.Group, dir}, Sudo: true})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("chown %s: exit code %d", dir, res.ExitCode)
	}
	return nil
}
