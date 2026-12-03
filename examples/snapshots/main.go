// Command snapshots writes a file, snapshots the sandbox's filesystem, and
// starts a second sandbox from the snapshot to show the file is there.
//
// Ported from the TypeScript example filesystem-snapshots and the Python
// example sandbox_03_snapshot_restore.
package main

import (
	"context"
	"fmt"
	"log"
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

	fmt.Println("Creating sandbox...")
	first, err := sandbox.Create(ctx, sandbox.CreateParams{Timeout: 2 * time.Minute})
	if err != nil {
		return err
	}
	defer first.Delete(cleanup, sandbox.DeleteParams{})

	const file = "/vercel/sandbox/hello-world"
	err = first.WriteFiles(ctx, []sandbox.File{{Path: file, Content: []byte("Hello World from Vercel Sandbox snapshots!\n")}})
	if err != nil {
		return err
	}
	fmt.Println("Wrote", file)

	// Taking a snapshot stops the session it was taken from.
	fmt.Println("Taking a snapshot...")
	snap, err := first.Snapshot(ctx, sandbox.SnapshotParams{Expiration: sandbox.Ptr(time.Hour)})
	if err != nil {
		return err
	}
	defer snap.Delete(cleanup)

	fmt.Println("Snapshots in this project:")
	page, err := sandbox.ListSnapshots(ctx, sandbox.ListSnapshotsParams{Limit: 10})
	if err != nil {
		return err
	}
	for _, s := range page.Items {
		fmt.Printf("- %s  created %s  %d MB\n", s.ID, s.CreatedAt.Format(time.RFC3339), s.SizeBytes/1024/1024)
	}

	fmt.Println("Creating a new sandbox from the snapshot...")
	second, err := sandbox.Create(ctx, sandbox.CreateParams{
		Source:  sandbox.SnapshotSource{SnapshotID: snap.ID()},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		return err
	}
	defer second.Delete(cleanup, sandbox.DeleteParams{})

	data, err := second.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: file})
	if err != nil {
		return err
	}
	fmt.Print("Read back in the new sandbox: ", string(data))
	return nil
}
