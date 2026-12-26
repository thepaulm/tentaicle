package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/thepaulm/tentaicle/internal/probe"
	"github.com/thepaulm/tentaicle/internal/tui"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	flags := flag.NewFlagSet("tentaicle-tui", flag.ContinueOnError)
	err := run(ctx, flags)
	cancel()
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, flags *flag.FlagSet) error {
	client, err := probe.OpenDashboard(flags, os.Args[1:])
	if err != nil {
		return err
	}
	defer client.Close()
	return tui.Run(ctx, client)
}
