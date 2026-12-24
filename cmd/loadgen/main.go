// Command loadgen sends load to the gateways of a benchmark. It reads its options as
// JSON from standard input and writes the result as JSON to standard output. The
// benchmark runs it in a container.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"api-gateway/internal/load"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	var opts load.Options
	if err := json.NewDecoder(os.Stdin).Decode(&opts); err != nil {
		return fmt.Errorf("read options: %w", err)
	}
	result, err := load.Run(ctx, opts)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return fmt.Errorf("write the result: %w", err)
	}
	return nil
}
