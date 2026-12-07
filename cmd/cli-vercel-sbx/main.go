// Command cli-vercel-sbx pokes at one Vercel sandbox by name: look at it, resume it,
// run a command in it, stop it. It is a test tool for checking what a
// stopped sandbox does when it is started again.
//
//	cli-vercel-sbx list
//	cli-vercel-sbx info    <name>             look, without starting it
//	cli-vercel-sbx resume  <name>             start it again and time the resume
//	cli-vercel-sbx exec    <name> -- <cmd> [args...]   run a command (resumes if stopped)
//	cli-vercel-sbx stop    <name>
//	cli-vercel-sbx move    <name> <region>    change the region it runs in, e.g. syd1
//	cli-vercel-sbx create  [name]             a new persistent sandbox (-region, -image)
//	cli-vercel-sbx delete  <name>             the sandbox and its snapshots
//	cli-vercel-sbx drive   list | create <name> | info <name> | delete <name>
//
// A drive is a directory that outlives sandboxes. Create one in a region
// (-region), then mount it with -mount drive:/path on create.
//
// Credentials are read from an env file (-env, default ".env"): VERCEL_TOKEN,
// VERCEL_TEAM_ID (or VERCEL_ORG_ID) and VERCEL_PROJECT_ID. The token is never
// printed.
//
// info and list only read. resume, exec and create start a session, which is
// billed until it stops: run `cli-vercel-sbx stop` afterwards, or pass -stop.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	sandbox "github.com/philipmuir/go-vercel-sandbox"
)

const usage = `usage: cli-vercel-sbx [flags] <command> [args]

commands:
  list                          sandboxes in the project
  info    <name>                metadata, sessions and snapshots (does not start it)
  resume  <name>                start a stopped sandbox and time it
  exec    <name> -- <cmd> ...   run a command, resuming the sandbox if needed
  stop    <name>                stop the current session
  move    <name> <region>       change the region the sandbox runs in (it must be stopped)
  create  [name]                create a persistent sandbox, using -region and -image
  delete  <name>                delete the sandbox and the snapshots only it uses
  drive list                    drives in the project
  drive create <name>           get a drive, creating it in -region if there is none
  drive info   <name>           metadata and named snapshots
  drive delete <name>           delete the drive, its data and its named snapshots

flags:
`

func main() {
	envFile := flag.String("env", ".env", "env file holding VERCEL_TOKEN, VERCEL_TEAM_ID and VERCEL_PROJECT_ID")
	timeout := flag.Duration("timeout", 5*time.Minute, "limit for the whole run")
	stopAfter := flag.Bool("stop", false, "after resume, exec or create, stop the sandbox again")
	region := flag.String("region", "", "create: region to run in, e.g. syd1 (default: the API's, iad1)")
	image := flag.String("image", "", "create: base image, e.g. vercel/sandbox/node:24 (default: the API's)")
	sudo := flag.Bool("sudo", false, "exec: run the command as root")
	mounts := flag.String("mount", "", "create: drives to mount, comma-separated, each drive:/path or drive:/path:snapshot")
	allow := flag.String("allow", "", "create: comma-separated domains the sandbox may reach; everything else is denied")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, *timeout)
	defer cancelTimeout()

	code, err := run(ctx, *envFile, *stopAfter, options{region: *region, image: *image, sudo: *sudo, mounts: *mounts, allow: *allow}, flag.Args())
	if err != nil {
		fmt.Fprintln(os.Stderr, "cli-vercel-sbx:", describe(err))
		if code == 0 {
			code = 1
		}
	}
	// os.Exit skips the deferred cancels, which is fine: the process is ending.
	os.Exit(code)
}

// options are the flags that only some commands read: region by create and
// drive create, image, mounts and allow by create, sudo by exec.
type options struct {
	region string
	image  string
	sudo   bool
	mounts string
	allow  string
}

func run(ctx context.Context, envFile string, stopAfter bool, opts options, args []string) (int, error) {
	client, err := newClient(envFile)
	if err != nil {
		return 1, err
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "list":
		return 0, list(ctx, client)
	case "info":
		name, _, err := nameAndRest(cmd, rest)
		if err != nil {
			return 2, err
		}
		return 0, info(ctx, client, name)
	case "resume":
		name, _, err := nameAndRest(cmd, rest)
		if err != nil {
			return 2, err
		}
		sb, err := resume(ctx, client, name)
		if err != nil {
			return 1, err
		}
		return 0, maybeStop(ctx, sb, stopAfter)
	case "exec":
		name, argv, err := nameAndRest(cmd, rest)
		if err != nil {
			return 2, err
		}
		if len(argv) > 0 && argv[0] == "--" {
			argv = argv[1:]
		}
		if len(argv) == 0 {
			return 2, errors.New("exec: give a command after the sandbox name, e.g. cli-vercel-sbx exec my-sandbox -- ls -la")
		}
		sb, err := resume(ctx, client, name)
		if err != nil {
			return 1, err
		}
		code, err := execIn(ctx, sb, argv, opts.sudo)
		// Stop even when the command failed: a session left running is billed.
		if stopErr := maybeStop(ctx, sb, stopAfter); stopErr != nil {
			err = errors.Join(err, stopErr)
		}
		return code, err
	case "stop":
		name, _, err := nameAndRest(cmd, rest)
		if err != nil {
			return 2, err
		}
		return 0, stop(ctx, client, name)
	case "move":
		name, more, err := nameAndRest(cmd, rest)
		if err != nil {
			return 2, err
		}
		if len(more) != 1 || more[0] == "" {
			return 2, errors.New("move: give the sandbox name and one region, e.g. cli-vercel-sbx move my-sandbox syd1")
		}
		return 0, move(ctx, client, name, sandbox.Region(more[0]))
	case "create":
		if len(rest) > 1 {
			return 2, errors.New("create: takes at most one argument, the sandbox name")
		}
		name := ""
		if len(rest) == 1 {
			name = rest[0]
		}
		sb, err := create(ctx, client, name, opts)
		if err != nil {
			return 1, err
		}
		return 0, maybeStop(ctx, sb, stopAfter)
	case "drive":
		if len(rest) == 0 {
			return 2, errors.New("drive: give list, create, info or delete")
		}
		return driveCommand(ctx, client, rest[0], rest[1:], opts)
	case "delete":
		name, _, err := nameAndRest(cmd, rest)
		if err != nil {
			return 2, err
		}
		return 0, deleteSandbox(ctx, client, name)
	default:
		return 2, fmt.Errorf("unknown command %q (run cli-vercel-sbx -h)", cmd)
	}
}

func nameAndRest(cmd string, args []string) (string, []string, error) {
	if len(args) == 0 || args[0] == "" || args[0] == "--" {
		return "", nil, fmt.Errorf("%s: sandbox name is required", cmd)
	}
	return args[0], args[1:], nil
}

// newClient builds a client from the env file. Values are passed to the SDK
// directly and never exported to the process environment.
func newClient(envFile string) (*sandbox.Client, error) {
	env, err := readEnvFile(envFile)
	if err != nil {
		return nil, err
	}
	teamID := env["VERCEL_TEAM_ID"]
	if teamID == "" {
		teamID = env["VERCEL_ORG_ID"]
	}
	creds := sandbox.Credentials{Token: env["VERCEL_TOKEN"], TeamID: teamID, ProjectID: env["VERCEL_PROJECT_ID"]}
	var missing []string
	if creds.Token == "" {
		missing = append(missing, "VERCEL_TOKEN")
	}
	if creds.TeamID == "" {
		missing = append(missing, "VERCEL_TEAM_ID")
	}
	if creds.ProjectID == "" {
		missing = append(missing, "VERCEL_PROJECT_ID")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s: missing %s", envFile, strings.Join(missing, ", "))
	}
	return sandbox.NewClient(sandbox.ClientOptions{Credentials: &creds, RequestTimeout: time.Minute})
}

// readEnvFile reads KEY=VALUE lines. It handles what a docker-compose env
// file holds: comments, blank lines, an optional "export " and values in
// single or double quotes. It does not expand variables.
func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read credentials: %w (pass -env <file>)", err)
	}
	defer f.Close()
	env := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		env[strings.TrimSpace(key)] = value
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return env, nil
}

func list(ctx context.Context, client *sandbox.Client) error {
	page, err := client.List(ctx, sandbox.ListParams{SortBy: "statusUpdatedAt", SortOrder: sandbox.SortDescending})
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSTATUS\tPERSISTENT\tREGION\tSTATUS SINCE\tSNAPSHOT")
	n := 0
	for sb, err := range page.All(ctx) {
		if err != nil {
			w.Flush()
			return err
		}
		fmt.Fprintf(w, "%s\t%s\t%t\t%s\t%s\t%s\n", sb.Name, sb.Status, sb.Persistent, sb.Region, when(sb.StatusUpdatedAt), dash(sb.CurrentSnapshotID))
		n++
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Printf("%d sandbox(es) in project %s\n", n, client.ProjectID())
	return nil
}

// info reads a sandbox without starting it.
func info(ctx context.Context, client *sandbox.Client, name string) error {
	sb, err := client.Get(ctx, sandbox.GetParams{Name: name, Resume: sandbox.Ptr(false)})
	if err != nil {
		return err
	}
	printInfo(sb)

	sessions, err := sb.ListSessions(ctx, sandbox.ListSessionsParams{Limit: 10, SortOrder: sandbox.SortDescending})
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	fmt.Printf("\nsessions (latest %d):\n", len(sessions.Items))
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "  ID\tSTATUS\tSTARTED\tSTOPPED\tRAN\tACTIVE CPU\tSTOP REASON\tFROM SNAPSHOT")
	for _, s := range sessions.Items {
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Status, when(s.StartedAt), when(s.StoppedAt),
			s.Duration.Round(time.Second), s.ActiveCPUDuration.Round(time.Millisecond), dash(string(s.StopReason)), dash(s.SourceSnapshotID))
	}
	if err := w.Flush(); err != nil {
		return err
	}

	snaps, err := sb.ListSnapshots(ctx, sandbox.ListSnapshotsParams{Limit: 10, SortOrder: sandbox.SortDescending})
	if err != nil {
		return fmt.Errorf("list snapshots: %w", err)
	}
	fmt.Printf("\nsnapshots (latest %d):\n", len(snaps.Items))
	w = tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "  ID\tSTATUS\tSIZE\tCREATED\tEXPIRES\tHOW\tFROM SESSION")
	for _, s := range snaps.Items {
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Status, size(s.SizeBytes), when(s.CreatedAt), when(s.ExpiresAt), dash(s.CreationMethod), dash(s.SourceSessionID))
	}
	return w.Flush()
}

// resume fetches the sandbox and starts it if it is stopped, reporting how
// long that took and whether the API says it resumed.
func resume(ctx context.Context, client *sandbox.Client, name string) (*sandbox.Sandbox, error) {
	resumed := false
	began := time.Now()
	sb, err := client.Get(ctx, sandbox.GetParams{
		Name:   name,
		Resume: sandbox.Ptr(true),
		OnResume: func(context.Context, *sandbox.Sandbox) error {
			resumed = true
			return nil
		},
	})
	took := time.Since(began)
	if err != nil {
		return nil, fmt.Errorf("resume (failed after %s): %w", took.Round(time.Millisecond), err)
	}
	if resumed {
		fmt.Fprintf(os.Stderr, "resumed %s in %s\n", name, took.Round(time.Millisecond))
	} else {
		fmt.Fprintf(os.Stderr, "%s was already running (fetched in %s)\n", name, took.Round(time.Millisecond))
	}
	printInfo(sb)
	return sb, nil
}

// execIn runs argv in the sandbox, streaming its output, and returns its
// exit code.
func execIn(ctx context.Context, sb *sandbox.Sandbox, argv []string, sudo bool) (int, error) {
	began := time.Now()
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: argv[0], Args: argv[1:], Sudo: sudo, Stdout: os.Stdout, Stderr: os.Stderr})
	if err != nil {
		return 1, fmt.Errorf("run %q: %w", argv[0], err)
	}
	fmt.Fprintf(os.Stderr, "exit code %d after %s\n", res.ExitCode, time.Since(began).Round(time.Millisecond))
	return res.ExitCode, nil
}

func maybeStop(ctx context.Context, sb *sandbox.Sandbox, stopAfter bool) error {
	if !stopAfter {
		fmt.Fprintf(os.Stderr, "%s is left running and is billed until it stops: cli-vercel-sbx stop %s\n", sb.Name(), sb.Name())
		return nil
	}
	// The run's context may already be cancelled (Ctrl-C, timeout); the stop
	// must still go out.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	return stopSandbox(ctx, sb)
}

func stop(ctx context.Context, client *sandbox.Client, name string) error {
	sb, err := client.Get(ctx, sandbox.GetParams{Name: name, Resume: sandbox.Ptr(false)})
	if err != nil {
		return err
	}
	if sb.Session() == nil || sb.Info().Status == sandbox.StatusStopped {
		fmt.Printf("%s is not running (status %s)\n", name, sb.Info().Status)
		return nil
	}
	return stopSandbox(ctx, sb)
}

// move changes the region the sandbox's next session runs in. The sandbox
// is not started.
func move(ctx context.Context, client *sandbox.Client, name string, region sandbox.Region) error {
	sb, err := client.Get(ctx, sandbox.GetParams{Name: name, Resume: sandbox.Ptr(false)})
	if err != nil {
		return err
	}
	before := sb.Info()
	if before.Status != sandbox.StatusStopped {
		return fmt.Errorf("move: %s is %s; stop it first (cli-vercel-sbx stop %s)", name, before.Status, name)
	}
	began := time.Now()
	if err := sb.Update(ctx, sandbox.UpdateParams{Region: region}); err != nil {
		return fmt.Errorf("move to %s: %w", region, err)
	}
	fmt.Fprintf(os.Stderr, "update accepted in %s\n", time.Since(began).Round(time.Millisecond))
	// Read it back: what the API now reports is the result, not what was asked for.
	after, err := client.Get(ctx, sandbox.GetParams{Name: name, Resume: sandbox.Ptr(false)})
	if err != nil {
		return fmt.Errorf("read back after move: %w", err)
	}
	printInfo(after)
	if got := after.Info().Region; got != region {
		return fmt.Errorf("move: asked for %s but the sandbox reports %s (was %s)", region, got, before.Region)
	}
	fmt.Fprintf(os.Stderr, "%s moved from %s to %s; its next session starts there\n", name, before.Region, region)
	return nil
}

// create makes a persistent sandbox with a five-minute session timeout and
// reports how long the first start took.
func create(ctx context.Context, client *sandbox.Client, name string, opts options) (*sandbox.Sandbox, error) {
	mounts, err := parseMounts(opts.mounts)
	if err != nil {
		return nil, err
	}
	params := sandbox.CreateParams{
		Name:       name,
		Region:     sandbox.Region(opts.region),
		Image:      opts.image,
		Persistent: sandbox.PersistenceOn,
		Timeout:    5 * time.Minute,
		Mounts:     mounts,
	}
	if opts.allow != "" {
		params.NetworkPolicy = &sandbox.NetworkPolicy{Allow: strings.Split(opts.allow, ",")}
	}
	began := time.Now()
	sb, err := client.Create(ctx, params)
	took := time.Since(began)
	if err != nil {
		return nil, fmt.Errorf("create (failed after %s): %w", took.Round(time.Millisecond), err)
	}
	fmt.Fprintf(os.Stderr, "created %s in %s\n", sb.Name(), took.Round(time.Millisecond))
	printInfo(sb)
	return sb, nil
}

// parseMounts reads the -mount flag: comma-separated drive:/path entries,
// each optionally ending in :snapshot for a read-only copy taken at mount time.
func parseMounts(spec string) (map[string]sandbox.Mount, error) {
	if spec == "" {
		return nil, nil
	}
	mounts := map[string]sandbox.Mount{}
	for _, entry := range strings.Split(spec, ",") {
		parts := strings.Split(entry, ":")
		if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || !strings.HasPrefix(parts[1], "/") {
			return nil, fmt.Errorf("-mount %q: want drive:/path or drive:/path:snapshot", entry)
		}
		m := sandbox.Mount{Drive: parts[0], Mode: sandbox.MountReadWrite}
		if len(parts) == 3 {
			if parts[2] != string(sandbox.MountSnapshot) && parts[2] != string(sandbox.MountReadWrite) {
				return nil, fmt.Errorf("-mount %q: mode must be read-write or snapshot", entry)
			}
			m.Mode = sandbox.MountMode(parts[2])
		}
		mounts[parts[1]] = m
	}
	return mounts, nil
}

func driveCommand(ctx context.Context, client *sandbox.Client, sub string, args []string, opts options) (int, error) {
	if sub == "list" {
		return 0, listDrives(ctx, client)
	}
	name, _, err := nameAndRest("drive "+sub, args)
	if err != nil {
		return 2, err
	}
	switch sub {
	case "create":
		began := time.Now()
		d, err := client.GetOrCreateDrive(ctx, sandbox.GetOrCreateDriveParams{Name: name, Region: sandbox.Region(opts.region)})
		if err != nil {
			return 1, fmt.Errorf("drive create: %w", err)
		}
		fmt.Fprintf(os.Stderr, "drive %s ready in %s\n", name, time.Since(began).Round(time.Millisecond))
		printDrive(d.Info())
		if opts.region != "" && d.Info().Region != sandbox.Region(opts.region) {
			return 1, fmt.Errorf("drive create: %s already exists in %s, not %s", name, d.Info().Region, opts.region)
		}
		return 0, nil
	case "info":
		d, err := client.GetDrive(ctx, name)
		if err != nil {
			return 1, err
		}
		printDrive(d.Info())
		snaps, err := d.ListSnapshots(ctx, sandbox.ListDriveSnapshotsParams{})
		if err != nil {
			return 1, fmt.Errorf("list drive snapshots: %w", err)
		}
		fmt.Printf("\nnamed snapshots (%d):\n", len(snaps.Items))
		for _, s := range snaps.Items {
			fmt.Printf("  %s  %s  created %s\n", s.Name, size(s.SizeBytes), when(s.CreatedAt))
		}
		return 0, nil
	case "delete":
		d, err := client.GetDrive(ctx, name)
		if err != nil {
			return 1, err
		}
		if err := d.Delete(ctx); err != nil {
			return 1, fmt.Errorf("drive delete: %w", err)
		}
		fmt.Printf("deleted drive %s, its data and its named snapshots\n", name)
		return 0, nil
	default:
		return 2, fmt.Errorf("drive: unknown command %q (list, create, info, delete)", sub)
	}
}

func listDrives(ctx context.Context, client *sandbox.Client) error {
	page, err := client.ListDrives(ctx, sandbox.ListDrivesParams{})
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tREGION\tMAX SIZE\tMOUNTED BY\tCREATED")
	n := 0
	for d, err := range page.All(ctx) {
		if err != nil {
			w.Flush()
			return err
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", d.Name, d.Region, size(d.MaxSizeBytes), dash(d.CurrentSandboxName), when(d.CreatedAt))
		n++
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Printf("%d drive(s) in project %s\n", n, client.ProjectID())
	return nil
}

func printDrive(d sandbox.DriveInfo) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	row := func(k string, v any) { fmt.Fprintf(w, "%s\t%v\n", k, v) }
	row("name", d.Name)
	row("id", d.ID)
	row("region", d.Region)
	row("max size", size(d.MaxSizeBytes))
	row("mounted read-write by", dash(d.CurrentSandboxName))
	row("forked from", dash(d.ParentDriveID))
	row("created", when(d.CreatedAt))
	row("updated", when(d.UpdatedAt))
	if err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, "cli-vercel-sbx: write output:", err)
	}
}

func deleteSandbox(ctx context.Context, client *sandbox.Client, name string) error {
	sb, err := client.Get(ctx, sandbox.GetParams{Name: name, Resume: sandbox.Ptr(false)})
	if err != nil {
		return err
	}
	if err := sb.Delete(ctx, sandbox.DeleteParams{DeleteOrphanSnapshots: true}); err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	fmt.Printf("deleted %s and the snapshots only it used\n", name)
	return nil
}

func stopSandbox(ctx context.Context, sb *sandbox.Sandbox) error {
	began := time.Now()
	res, err := sb.Stop(ctx)
	if err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	fmt.Fprintf(os.Stderr, "stopped %s in %s: session %s ran %s, active CPU %s\n", sb.Name(), time.Since(began).Round(time.Millisecond),
		res.Session.ID, res.Session.Duration.Round(time.Second), res.Session.ActiveCPUDuration.Round(time.Millisecond))
	if res.Snapshot != nil {
		fmt.Fprintf(os.Stderr, "snapshot on stop: %s (%s, %s)\n", res.Snapshot.ID, res.Snapshot.Status, size(res.Snapshot.SizeBytes))
	}
	return nil
}

func printInfo(sb *sandbox.Sandbox) {
	i := sb.Info()
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	row := func(k string, v any) { fmt.Fprintf(w, "%s\t%v\n", k, v) }
	row("name", i.Name)
	row("status", fmt.Sprintf("%s (since %s)", i.Status, when(i.StatusUpdatedAt)))
	row("persistent", i.Persistent)
	row("region", i.Region)
	row("image", dash(i.Image))
	row("size", fmt.Sprintf("%d vCPU, %d MB", i.VCPUs, i.Memory))
	row("session timeout", i.Timeout)
	row("created", when(i.CreatedAt))
	row("expires", when(i.ExpiresAt))
	row("current session", dash(i.CurrentSessionID))
	row("current snapshot", dash(i.CurrentSnapshotID))
	row("total run time", i.TotalDuration.Round(time.Second))
	row("total active CPU", i.TotalActiveCPUDuration.Round(time.Millisecond))
	if len(i.Tags) > 0 {
		row("tags", i.Tags)
	}
	if len(i.Mounts) > 0 {
		row("mounts", len(i.Mounts))
	}
	if s := sb.Session(); s != nil {
		si := s.Info()
		row("session", fmt.Sprintf("%s %s, started %s, from snapshot %s", si.ID, si.Status, when(si.StartedAt), dash(si.SourceSnapshotID)))
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, "cli-vercel-sbx: write output:", err)
	}
}

// describe adds what the API said to an error, so a refusal reads as more
// than a status code.
func describe(err error) string {
	if errors.Is(err, fs.ErrNotExist) {
		return err.Error() + " (no such sandbox in this project: check the name with cli-vercel-sbx list)"
	}
	var apiErr *sandbox.APIError
	if errors.As(err, &apiErr) && apiErr.Code != "" && !strings.Contains(err.Error(), apiErr.Code) {
		return fmt.Sprintf("%s [%s]", err, apiErr.Code)
	}
	return err.Error()
}

func when(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	stamp := t.Local().Format("2006-01-02 15:04:05")
	if d := time.Until(t); d > 0 {
		return fmt.Sprintf("%s (in %s)", stamp, d.Round(time.Second))
	}
	return fmt.Sprintf("%s (%s ago)", stamp, time.Since(t).Round(time.Second))
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func size(b int64) string {
	switch {
	case b <= 0:
		return "-"
	case b < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(b)/(1<<10))
	case b < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	default:
		return fmt.Sprintf("%.2f GB", float64(b)/(1<<30))
	}
}
