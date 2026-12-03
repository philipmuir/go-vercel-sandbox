// Command basics walks through the everyday operations: running commands,
// writing files, a background process and signals, then stopping, updating,
// resuming and deleting the sandbox.
//
// Ported from the TypeScript example sandbox-basics.
//
// Every example needs live credentials: either VERCEL_OIDC_TOKEN (from
// `vercel link` then `vercel env pull`), or VERCEL_TOKEN with VERCEL_TEAM_ID
// and VERCEL_PROJECT_ID.
package main

import (
	"context"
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

// output runs a command and returns what it printed.
func output(ctx context.Context, sb *sandbox.Sandbox, cmd string, args ...string) (string, error) {
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: cmd, Args: args})
	if err != nil {
		return "", err
	}
	return res.Stdout(ctx)
}

func run(ctx context.Context) error {
	fmt.Println("Creating sandbox...")
	sb, err := sandbox.Create(ctx, sandbox.CreateParams{Timeout: 5 * time.Minute, Persistent: sandbox.PersistenceOn})
	if err != nil {
		return err
	}
	// Whatever happens below, do not leave the sandbox behind.
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer stop()
		if err := sb.Delete(cleanup, sandbox.DeleteParams{}); err != nil {
			log.Printf("delete: %v", err)
		}
	}()
	fmt.Printf("Sandbox %s created\n\n", sb.Name())

	// 1. Where are we, and what is here?
	pwd, err := output(ctx, sb, "pwd")
	if err != nil {
		return err
	}
	fmt.Print("Working directory: ", pwd)
	ls, err := output(ctx, sb, "ls", "-la")
	if err != nil {
		return err
	}
	fmt.Println(ls)

	// 2. Which tools are installed? A non-zero exit is a result, not an error.
	fmt.Println("Available tools:")
	for _, tool := range []string{"node", "npm", "python3", "git", "curl", "go"} {
		res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "which", Args: []string{tool}})
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			fmt.Printf("  %-8s not found\n", tool)
			continue
		}
		path, _ := res.Stdout(ctx)
		fmt.Printf("  %-8s %s\n", tool, strings.TrimSpace(path))
	}

	// 3. Environment variables are set per command.
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
		Cmd:  "sh",
		Args: []string{"-c", `echo "greeting: $MY_GREETING"`},
		Env:  map[string]string{"MY_GREETING": "hello from the sandbox"},
	})
	if err != nil {
		return err
	}
	greeting, _ := res.Stdout(ctx)
	fmt.Print("\n", greeting)

	// 4. Write an executable script and run it with arguments.
	err = sb.WriteFiles(ctx, []sandbox.File{{
		Path:    "hello.sh",
		Mode:    0o755,
		Content: []byte("#!/bin/bash\necho \"Hello from a script in $(pwd)\"\necho \"Arguments: $@\"\n"),
	}})
	if err != nil {
		return err
	}
	script, err := output(ctx, sb, "./hello.sh", "arg1", "arg2")
	if err != nil {
		return err
	}
	fmt.Print(script)

	// 5. A background process, stopped with a signal.
	err = sb.WriteFiles(ctx, []sandbox.File{{
		Path: "long_process.sh",
		Mode: 0o755,
		Content: []byte(`#!/bin/bash
echo "Starting long process (PID: $$)..."
trap 'echo "Received SIGTERM, cleaning up..."; exit 0' TERM
for i in {1..10}; do
  echo "Working... step $i"
  sleep 2
done
echo "Process completed normally"
`),
	}})
	if err != nil {
		return err
	}
	fmt.Println("\nStarting a long-running process in the background...")
	cmd, err := sb.StartCommand(ctx, sandbox.RunCommandParams{Cmd: "./long_process.sh"})
	if err != nil {
		return err
	}
	time.Sleep(3 * time.Second)
	fmt.Println("Sending SIGTERM...")
	if err := cmd.Kill(ctx, sandbox.SIGTERM); err != nil {
		return err
	}
	fin, err := cmd.Wait(ctx)
	if err != nil {
		return err
	}
	bg, err := fin.Stdout(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("Exited with %d. Output:\n%s\n", fin.ExitCode, bg)

	// 6. Files and directories.
	err = sb.WriteFiles(ctx, []sandbox.File{
		{Path: "test/file1.txt", Content: []byte("This is file 1")},
		{Path: "test/nested/file2.txt", Content: []byte("This is file 2 in a nested directory")},
	})
	if err != nil {
		return err
	}
	files, err := output(ctx, sb, "find", "test", "-type", "f")
	if err != nil {
		return err
	}
	fmt.Print("Created files:\n", files, "\n")

	// 7. Stop, change the configuration, and pick up where we left off.
	fmt.Println("Stopping the sandbox...")
	if _, err := sb.Stop(ctx); err != nil {
		return err
	}
	if err := sb.Update(ctx, sandbox.UpdateParams{VCPUs: 2}); err != nil {
		return err
	}
	// The next operation finds the session stopped and resumes the sandbox.
	fmt.Println("Resuming with 2 vCPUs...")
	files, err = output(ctx, sb, "find", "test", "-type", "f")
	if err != nil {
		return err
	}
	fmt.Print("Files after resuming:\n", files, "\n")

	nproc, err := output(ctx, sb, "nproc")
	if err != nil {
		return err
	}
	fmt.Print("CPUs: ", nproc)
	fmt.Println("Deleting the sandbox...")
	return nil
}
