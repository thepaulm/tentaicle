package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/thepaulm/tentaicle/internal/probe"
	"github.com/thepaulm/tentaicle/internal/tui"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	flags := flag.NewFlagSet("tentaicle-tui", flag.ContinueOnError)
	logger := log.New(os.Stderr, "", 0)
	err := run(ctx, flags, logger)
	cancel()
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, flags *flag.FlagSet, logger *log.Logger) error {
	client, err := probe.OpenDashboard(flags, os.Args[1:], logger)
	if err != nil {
		return err
	}
	defer client.Close()
	return tui.Run(ctx, client)
}
