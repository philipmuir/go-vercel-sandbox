// Command network-policy gives a sandbox access to one API and nothing
// else, and has the network layer add the API token to requests so that the
// token never exists inside the sandbox.
//
// Set GITHUB_TOKEN to raise GitHub's rate limit; the example works without.
//
// Ported from the Python example sandbox_01_async_code_review, reduced to
// its network-policy part.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	sandbox "github.com/philipmuir/go-vercel-sandbox"
	"github.com/philipmuir/go-vercel-sandbox/examples/internal/teardown"
)

func githubPolicy(token string) *sandbox.NetworkPolicy {
	if token == "" {
		return &sandbox.NetworkPolicy{Allow: []string{"api.github.com"}}
	}
	return &sandbox.NetworkPolicy{
		Rules: map[string][]sandbox.NetworkPolicyRule{
			"api.github.com": {{
				// Only GET requests get the credential.
				Match: &sandbox.NetworkPolicyMatch{Method: []string{"GET"}},
				Transform: []sandbox.NetworkTransformer{{Headers: map[string]string{
					"Authorization":        "Bearer " + token,
					"X-GitHub-Api-Version": "2022-11-28",
				}}},
			}},
		},
	}
}

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

// status fetches a URL from inside the sandbox and reports the HTTP status,
// or "blocked" when the request could not be made at all.
func status(ctx context.Context, sb *sandbox.Sandbox, url string) (string, error) {
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
		Cmd:  "curl",
		Args: []string{"-s", "-o", "/dev/null", "-w", "%{http_code}", "--max-time", "10", url},
	})
	if err != nil {
		return "", err
	}
	out, err := res.Stdout(ctx)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 || strings.TrimSpace(out) == "000" {
		return "blocked", nil
	}
	return strings.TrimSpace(out), nil
}

func run(ctx context.Context) error {
	policy := githubPolicy(os.Getenv("GITHUB_TOKEN"))
	// Validate catches a malformed policy before any request is made.
	if err := policy.Validate(); err != nil {
		return err
	}

	sb, err := sandbox.Create(ctx, sandbox.CreateParams{Timeout: 2 * time.Minute, NetworkPolicy: policy})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, sb)

	for _, url := range []string{"https://api.github.com/rate_limit", "https://example.com"} {
		s, err := status(ctx, sb, url)
		if err != nil {
			return err
		}
		fmt.Printf("%-36s %s\n", url, s)
	}

	// The token was injected on the way out. Inside the sandbox there is
	// nothing to steal.
	env, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "sh", Args: []string{"-c", "env | grep -ci token || true"}})
	if err != nil {
		return err
	}
	count, _ := env.Stdout(ctx)
	fmt.Print("environment variables mentioning a token inside the sandbox: ", count)

	// Policies can change while the sandbox runs.
	fmt.Println("Switching to deny-all...")
	if _, err := sb.UpdateNetworkPolicy(ctx, sandbox.DenyAll()); err != nil {
		return err
	}
	s, err := status(ctx, sb, "https://api.github.com/rate_limit")
	if err != nil {
		return err
	}
	fmt.Printf("%-36s %s\n", "https://api.github.com/rate_limit", s)
	return nil
}
