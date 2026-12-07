// Package teardown gives every example the same ending: stop the sandbox
// and leave it for inspection, or delete it when run with --cleanup.
package teardown

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
)

var cleanup = flag.Bool("cleanup", false, "delete the sandbox on exit instead of leaving it stopped for inspection")

// Sandbox ends an example's use of sb. By default the sandbox is stopped,
// so it costs nothing further but can still be inspected in the dashboard
// or resumed. With --cleanup it is deleted, along with any snapshots that
// no other sandbox uses.
//
// It is meant to be deferred, so it reports problems on stderr instead of
// returning them, and it works even if ctx has already been cancelled.
func Sandbox(ctx context.Context, sb *sandbox.Sandbox) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()

	if *cleanup {
		if err := sb.Delete(ctx, sandbox.DeleteParams{DeleteOrphanSnapshots: true}); err != nil {
			fmt.Fprintf(os.Stderr, "could not delete sandbox %s: %v\n", sb.Name(), err)
			return
		}
		fmt.Fprintf(os.Stderr, "deleted sandbox %s\n", sb.Name())
		return
	}

	if s := sb.Session(); s != nil && s.Info().Status == sandbox.StatusRunning {
		if _, err := sb.Stop(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "could not stop sandbox %s: %v\n", sb.Name(), err)
			return
		}
	}
	fmt.Fprintf(os.Stderr, "left sandbox %s stopped for inspection; run with --cleanup to delete it\n", sb.Name())
}

// Snapshot deletes snap when run with --cleanup, and otherwise leaves it.
func Snapshot(ctx context.Context, snap *sandbox.Snapshot) {
	if !*cleanup {
		fmt.Fprintf(os.Stderr, "left snapshot %s; run with --cleanup to delete it\n", snap.ID())
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := snap.Delete(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "could not delete snapshot %s: %v\n", snap.ID(), err)
	}
}

// Drive deletes d, its data and its named snapshots when run with --cleanup,
// and otherwise leaves it: a sandbox left stopped for inspection still
// mounts it. A drive is billed for the data it holds until it is deleted.
//
// Defer it before the sandboxes that mount the drive, so that it runs after
// they are gone: a drive mounted read-write cannot be deleted.
func Drive(ctx context.Context, d *sandbox.Drive) {
	if !*cleanup {
		fmt.Fprintf(os.Stderr, "left drive %s; run with --cleanup to delete it\n", d.Name())
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := deleteDrive(ctx, d); err != nil {
		fmt.Fprintf(os.Stderr, "could not delete drive %s: %v\n", d.Name(), err)
		return
	}
	fmt.Fprintf(os.Stderr, "deleted drive %s\n", d.Name())
}

// deleteDrive deletes d, trying again while the API answers 409. A drive
// stays attached for a moment after the sandbox that mounted it read-write
// is deleted while still running.
func deleteDrive(ctx context.Context, d *sandbox.Drive) error {
	for {
		err := d.Delete(ctx)
		var apiErr *sandbox.APIError
		if err == nil || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(2 * time.Second):
		}
	}
}
