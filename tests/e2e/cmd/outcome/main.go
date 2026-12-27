// Command outcome waits for SIGTERM, then prints the outcome document in the
// file of its argument, or null when there is no document.
//
// It runs in a sidecar next to the stub. Kubernetes stops a sidecar after the
// other containers of the pod end, so its log has the outcome of a container
// that was killed.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "Usage: outcome <file>")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	<-ctx.Done()
	stop()
	if err := report(os.Args[1], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "outcome:", err)
		os.Exit(1)
	}
}

func report(path string, stdout io.Writer) error {
	data, err := os.ReadFile(path) //nolint:gosec // The path is the argument of the command.
	if errors.Is(err, fs.ErrNotExist) {
		data = []byte("null")
	} else if err != nil {
		return err
	}
	var line bytes.Buffer
	if err := json.Compact(&line, data); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	line.WriteByte('\n')
	_, err = line.WriteTo(stdout)
	return err
}
