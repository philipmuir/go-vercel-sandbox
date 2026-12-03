// Command users writes one function against the ExecutionContext interface
// and runs it as the sandbox, as a pinned session and as two Linux users,
// then shows that the users cannot read each other's files.
//
// Ported from the Python example sandbox_10_users.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"strings"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
	"github.com/philipmuir/vercel-sandbox-go/examples/internal/teardown"
)

// greet needs only the ability to write a file and run a command, so it
// works on anything that can do both.
func greet(ctx context.Context, ec sandbox.ExecutionContext) (string, error) {
	fsys := sandbox.NewFileSystem(ec)
	if err := fsys.WriteFile(ctx, "greeting.txt", []byte("hello from a generic consumer\n"), 0); err != nil {
		return "", err
	}
	res, err := ec.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "cat", Args: []string{"greeting.txt"}})
	if err != nil {
		return "", err
	}
	return res.Stdout(ctx)
}

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	sb, err := sandbox.Create(ctx, sandbox.CreateParams{Timeout: 3 * time.Minute})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, sb)

	alice, err := sb.CreateUser(ctx, "alice")
	if err != nil {
		return err
	}
	bob, err := sb.CreateUser(ctx, "bob")
	if err != nil {
		return err
	}

	executors := map[string]sandbox.ExecutionContext{"sandbox": sb, "session": sb.Session(), "alice": alice, "bob": bob}
	for _, who := range []string{"sandbox", "session", "alice", "bob"} {
		out, err := greet(ctx, executors[who])
		if err != nil {
			return fmt.Errorf("%s: %w", who, err)
		}
		fmt.Printf("%-8s %s", who+":", out)
	}

	// A file only Alice may read.
	err = alice.WriteFiles(ctx, []sandbox.File{{Path: "secret.txt", Content: []byte("alice only"), Mode: 0o600}})
	if err != nil {
		return err
	}
	denied, err := bob.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "cat", Args: []string{"/home/alice/secret.txt"}})
	if err != nil {
		return err
	}
	if denied.ExitCode == 0 {
		return fmt.Errorf("user isolation failed: bob read alice's file")
	}
	fmt.Println("Bob cannot read Alice's private files")

	who, err := alice.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "whoami"})
	if err != nil {
		return err
	}
	name, _ := who.Stdout(ctx)
	fmt.Printf("%s works in %s\n", strings.TrimSpace(name), alice.HomeDir())

	// An existing user needs no creation. Root's home is /root.
	root, err := sb.AsUser("root")
	if err != nil {
		return err
	}
	pwd, err := root.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "pwd"})
	if err != nil {
		return err
	}
	dir, _ := pwd.Stdout(ctx)
	fmt.Print("root works in ", dir)

	// A group with a shared directory both users can write to.
	devs, err := sb.CreateGroup(ctx, "devs")
	if err != nil {
		return err
	}
	for _, u := range []*sandbox.User{alice, bob} {
		if err := u.AddToGroup(ctx, devs.Name); err != nil {
			return err
		}
	}
	shared := devs.SharedDir + "/notes.txt"
	if _, err := alice.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "sh", Args: []string{"-c", "echo 'from alice' > " + shared}}); err != nil {
		return err
	}
	read, err := bob.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "cat", Args: []string{shared}})
	if err != nil {
		return err
	}
	note, _ := read.Stdout(ctx)
	fmt.Print("Bob reads the shared note: ", note)
	return nil
}
