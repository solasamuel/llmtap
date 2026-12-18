// Command llmtap captures real LLM traffic as golden cases and replays it
// against prompt, model or parameter changes with an LLM-judge verdict.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/solasamuel/llmtap/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv)
	stop()
	os.Exit(code)
}
