// Command dev-server clones a Next.js app into a sandbox, installs its
// dependencies, starts the development server in the background and prints
// its public URL. Press Ctrl-C to stop the sandbox.
//
// Ported from the TypeScript example dev-server.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
)

func main() {
	// Ctrl-C cancels the context, which ends the wait below.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	fmt.Println("Creating sandbox from a Git repository...")
	sb, err := sandbox.Create(ctx, sandbox.CreateParams{
		Source:  sandbox.GitSource{URL: "https://github.com/vercel/sandbox-example-next.git"},
		Timeout: 5 * time.Minute,
		Ports:   []int{3000},
	})
	if err != nil {
		return err
	}
	defer func() {
		fmt.Println("\nShutting down...")
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sb.Stop(cleanup); err != nil {
			log.Printf("stop: %v", err)
		}
	}()

	fmt.Println("Installing dependencies...")
	install, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
		Cmd:    "npm",
		Args:   []string{"install", "--loglevel", "info"},
		Cwd:    "sandbox-example-next",
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	})
	if err != nil {
		return err
	}
	if install.ExitCode != 0 {
		return fmt.Errorf("npm install exited with status %d", install.ExitCode)
	}

	fmt.Println("Starting the development server...")
	server, err := sb.StartCommand(ctx, sandbox.RunCommandParams{
		Cmd:    "npm",
		Args:   []string{"run", "dev"},
		Cwd:    "sandbox-example-next",
		Stdout: os.Stdout, // copied in the background until the command ends
		Stderr: os.Stderr,
	})
	if err != nil {
		return err
	}
	defer server.Close()

	url, err := sb.Domain(3000)
	if err != nil {
		return err
	}
	fmt.Println("URL:", url)

	// Block until the server exits or the user interrupts.
	fin, err := server.Wait(ctx)
	if ctx.Err() != nil {
		return nil // interrupted: the deferred Stop cleans up
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("dev server exited with status %d", fin.ExitCode)
}
