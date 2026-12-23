package pdf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"time"
)

// ChildCommand is the single argument that makes the binary a render child: a
// program that calls Render calls Child when it is started with it, before it
// reads any configuration.
const ChildCommand = "render-pdf"

const childMemory = 1 << 30

// renderTimeout is how long a child may run.
var renderTimeout = 60 * time.Second

// maxInput is the largest document, as JSON, that a child accepts.
var maxInput = 256 << 20

var errTooLarge = errors.New("pdf: the document is too large to render")

// renderSlot lets one child run at a time.
var renderSlot = make(chan struct{}, 1)

// Render runs Build in a child process: this binary started again with
// ChildCommand and an empty environment, the document as JSON on stdin and the
// PDF on stdout.
//
// Only one child runs at a time; other callers wait their turn. The child is
// ended after 60 seconds or when ctx ends.
//
// **On failure:** returns ctx.Err() when ctx ended first,
// context.DeadlineExceeded when the child ran too long, and otherwise the
// child's error with the end of what it wrote to stderr.
func Render(ctx context.Context, doc Document) ([]byte, error) {
	select {
	case renderSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-renderSlot }()

	ctx, cancel := context.WithTimeout(ctx, renderTimeout)
	defer cancel()
	// The select above picks at random when both are ready.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("pdf: encode document: %w", err)
	}
	if len(data) > maxInput {
		return nil, errTooLarge
	}
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("pdf: find own binary: %w", err)
	}
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, self, ChildCommand)
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tail := errOut.Bytes()
		tail = tail[max(0, len(tail)-2048):]
		return nil, fmt.Errorf("pdf: render child: %w: %s", err, bytes.TrimSpace(tail))
	}
	return out.Bytes(), nil
}

// Child is the child's side of Render: it reads a document as JSON from in and
// writes its PDF to out, under a memory limit of 1 GiB.
//
// **On input above 256 MiB:** returns an error and draws nothing.
func Child(in io.Reader, out io.Writer) error {
	debug.SetMemoryLimit(childMemory)
	data, err := io.ReadAll(io.LimitReader(in, int64(maxInput)+1))
	if err != nil {
		return fmt.Errorf("pdf: read document: %w", err)
	}
	if len(data) > maxInput {
		return errTooLarge
	}
	var doc Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("pdf: decode document: %w", err)
	}
	drawn, err := Build(doc)
	if err != nil {
		return err
	}
	_, err = out.Write(drawn)
	return err
}
