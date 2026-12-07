// Command charts runs a Python script that draws a chart inside a sandbox
// and downloads the resulting image.
//
// Ported from the TypeScript example charts-python. That example asks a
// language model to write the script; here the script is fixed, so the
// example needs nothing but sandbox credentials. Swap in generated code to
// run untrusted scripts the same way.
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

const script = `import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt

months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"]
temps = [0.6, 1.4, 4.8, 9.9, 14.3, 17.4, 19.6, 19.2, 14.9, 9.9, 4.9, 1.8]

fig, ax = plt.subplots(figsize=(9, 5))
ax.plot(months, temps, marker="o", color="tab:red")
ax.set_title("Average temperature in Berlin")
ax.set_ylabel("°C")
ax.grid(True, alpha=0.3)
fig.savefig("berlin_weather.png", dpi=120)
print("saved berlin_weather.png")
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
	fmt.Println("Creating sandbox...")
	sb, err := sandbox.Create(ctx, sandbox.CreateParams{Image: "vercel/sandbox/python:3.14", Timeout: 5 * time.Minute})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, sb)

	fmt.Println("Installing matplotlib...")
	install, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
		Cmd:    "uv",
		Args:   []string{"pip", "install", "--system", "matplotlib"},
		Sudo:   true,
		Stderr: os.Stderr,
	})
	if err != nil {
		return err
	}
	if install.ExitCode != 0 {
		return fmt.Errorf("uv exited with status %d", install.ExitCode)
	}

	fmt.Println("Running the script...")
	if err := sb.WriteFiles(ctx, []sandbox.File{{Path: "generate_chart.py", Content: []byte(script)}}); err != nil {
		return err
	}
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "python", Args: []string{"generate_chart.py"}})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		stderr, _ := res.Stderr(ctx)
		return fmt.Errorf("the script failed:\n%s", stderr)
	}

	// The image is streamed straight to disk.
	path, err := sb.DownloadFile(ctx, sandbox.ReadFileParams{Path: "berlin_weather.png"}, "berlin_weather.png", sandbox.DownloadOptions{})
	if err != nil {
		return err
	}
	fmt.Println("Image saved as", path)
	return nil
}
