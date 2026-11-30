//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	gce "github.com/colony-2/pulse-gce"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch {
	case len(os.Args) == 1:
		err = gce.RunGuest(ctx)
	case len(os.Args) == 2 && os.Args[1] == "canary":
		err = gce.RunCanary(ctx)
	default:
		err = fmt.Errorf("unknown guest mode")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
