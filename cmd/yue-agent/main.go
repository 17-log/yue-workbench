package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/17-log/yue-workbench/internal/agent"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	code := agent.RunCLI(ctx, os.Args[1:], agent.CLIOptions{ProgName: "yue-agent", DefaultGUI: true})
	cancel()
	os.Exit(code)
}
