package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"resin/tavernkeep/internal/cli"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := cli.Run(ctx, os.Args[1:]); err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "Interrupted. Check pylon status or pylon logs <server> before retrying.")
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, "pylon:", err)
		os.Exit(1)
	}
}
