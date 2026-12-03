// Command install-packages installs a system package as root, then uses it:
// it installs Go inside the sandbox and runs a Go program there.
//
// Ported from the TypeScript example install-packages.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
	"github.com/philipmuir/vercel-sandbox-go/examples/internal/teardown"
)

const program = `package main

import "fmt"

func main() {
	fmt.Println("Hello, World from Go in Sandbox!")
}
`

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	sb, err := sandbox.Create(ctx, sandbox.CreateParams{Image: "vercel/sandbox/arch", Timeout: 5 * time.Minute})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, sb)

	fmt.Println("Installing Go...")
	install, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
		Cmd:    "pacman",
		Args:   []string{"-Sy", "--noconfirm", "--needed", "go"},
		Sudo:   true, // package managers need root
		Stderr: os.Stderr,
	})
	if err != nil {
		return err
	}
	if install.ExitCode != 0 {
		return fmt.Errorf("pacman exited with status %d", install.ExitCode)
	}

	fmt.Println("Writing hello.go...")
	if err := sb.WriteFiles(ctx, []sandbox.File{{Path: "hello.go", Content: []byte(program)}}); err != nil {
		return err
	}

	fmt.Println("Running it...")
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "go", Args: []string{"run", "hello.go"}, Stderr: os.Stderr})
	if err != nil {
		return err
	}
	out, err := res.Stdout(ctx)
	if err != nil {
		return err
	}
	fmt.Print("Output: ", out)
	return nil
}
