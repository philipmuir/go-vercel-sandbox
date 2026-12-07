// Command private-repo creates a sandbox from a private Git repository.
//
// Set GIT_REPO_URL to the repository and GIT_ACCESS_TOKEN to a token that
// can read it. For GitHub, use a fine-grained or classic personal access
// token, or a GitHub App installation token.
//
// Ported from the TypeScript example private-repo.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path"
	"strings"
	"time"

	sandbox "github.com/philipmuir/go-vercel-sandbox"
	"github.com/philipmuir/go-vercel-sandbox/examples/internal/teardown"
)

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	repo, token := os.Getenv("GIT_REPO_URL"), os.Getenv("GIT_ACCESS_TOKEN")
	if repo == "" || token == "" {
		return errors.New("set GIT_REPO_URL and GIT_ACCESS_TOKEN")
	}

	sb, err := sandbox.Create(ctx, sandbox.CreateParams{
		Source: sandbox.GitSource{
			URL:      repo,
			Username: "x-access-token",
			Password: token,
			Depth:    1,
		},
		Timeout: 5 * time.Minute,
	})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, sb)

	// The repository is cloned into a directory named after it.
	dir := strings.TrimSuffix(path.Base(repo), ".git")
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "ls", Args: []string{"-la"}, Cwd: dir})
	if err != nil {
		return err
	}
	out, err := res.Stdout(ctx)
	if err != nil {
		return err
	}
	fmt.Print("Repository contents:\n", out)
	return nil
}
