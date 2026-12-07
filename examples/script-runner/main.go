// Command script-runner wraps a script as a function: it uploads the script
// and its input, cuts off network access, runs it, and reads the result.
//
// Ported from the Python example sandbox_02_sync_script_runner.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	sandbox "github.com/philipmuir/go-vercel-sandbox"
	"github.com/philipmuir/go-vercel-sandbox/examples/internal/teardown"
)

const tool = `import argparse, json, sys
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--input", required=True)
parser.add_argument("--output", required=True)
parser.add_argument("--uppercase", action="store_true")
args = parser.parse_args()

print(f"reading {args.input}", file=sys.stderr)
lines = Path(args.input).read_text().splitlines()
if args.uppercase:
    lines = [line.upper() for line in lines]
Path(args.output).write_text(json.dumps({"line_count": len(lines), "preview": lines[:3]}, indent=2) + "\n")
print(f"wrote {args.output}")
`

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := runScript(ctx, "ship the go example\nkeep logs visible\n", tool)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(out)
}

func runScript(ctx context.Context, input, script string) (string, error) {
	sb, err := sandbox.Create(ctx, sandbox.CreateParams{Image: "vercel/sandbox/python:3.14", Timeout: time.Minute})
	if err != nil {
		return "", err
	}
	// Deferred cleanup plays the part of Python's "with" block.
	defer teardown.Sandbox(ctx, sb)

	// Parent directories are created as part of the upload.
	err = sb.WriteFiles(ctx, []sandbox.File{
		{Path: "workspace/tool.py", Content: []byte(script)},
		{Path: "workspace/input.txt", Content: []byte(input)},
	})
	if err != nil {
		return "", err
	}

	// The script only touches local files, so block outbound traffic before
	// running it. Update applies the policy to the running session and saves
	// it for future ones.
	if err := sb.Update(ctx, sandbox.UpdateParams{NetworkPolicy: sandbox.DenyAll()}); err != nil {
		return "", err
	}

	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
		Cmd:    "python",
		Args:   []string{"workspace/tool.py", "--input", "workspace/input.txt", "--output", "workspace/output.json", "--uppercase"},
		Stdout: os.Stderr, // the tool's chatter goes to our stderr
		Stderr: os.Stderr,
	})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("the script exited with status %d", res.ExitCode)
	}

	out, err := sb.FS().ReadFile(ctx, "workspace/output.json")
	return string(out), err
}
