// Command streaming-files uploads a large local file to a sandbox and
// downloads it again, without holding either copy in memory.
//
// Ported from the Python example sandbox_06_streaming_files.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
	"github.com/philipmuir/vercel-sandbox-go/examples/internal/teardown"
)

const dataSize = 8 << 20 // 8 MiB

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "sandbox-streaming-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	source := filepath.Join(dir, "source.bin")
	if err := os.WriteFile(source, bytes.Repeat([]byte{1}, dataSize), 0o600); err != nil {
		return err
	}

	sb, err := sandbox.Create(ctx, sandbox.CreateParams{Timeout: 2 * time.Minute})
	if err != nil {
		return err
	}
	defer teardown.Sandbox(ctx, sb)

	// Upload: give the file as a Reader with its Size and it is streamed
	// into the request as it is read.
	f, err := os.Open(source)
	if err != nil {
		return err
	}
	defer f.Close()
	err = sb.WriteFiles(ctx, []sandbox.File{{Path: "workspace/reference.bin", Reader: f, Size: dataSize, Mode: 0o600}})
	if err != nil {
		return err
	}
	fmt.Printf("Uploaded %d bytes\n", dataSize)

	// Download: ReadFile returns the response body, so io.Copy moves it to
	// disk in chunks. DownloadFile does the same in one call.
	rc, err := sb.ReadFile(ctx, sandbox.ReadFileParams{Path: "workspace/reference.bin"})
	if err != nil {
		return err
	}
	defer rc.Close()
	target, err := os.Create(filepath.Join(dir, "target.bin"))
	if err != nil {
		return err
	}
	defer target.Close()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(target, sum), rc)
	if err != nil {
		return err
	}
	fmt.Printf("Downloaded %d bytes\n", n)

	want := sha256.Sum256(bytes.Repeat([]byte{1}, dataSize))
	if n != dataSize || !bytes.Equal(sum.Sum(nil), want[:]) {
		return fmt.Errorf("the downloaded file does not match what was uploaded")
	}
	fmt.Println("Streaming transfer complete: contents match")
	return nil
}
