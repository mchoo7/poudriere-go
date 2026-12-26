package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"poudriere/internal/build"
	"poudriere/internal/cli"
)

func main() {
	if filepath.Base(os.Args[0]) == "poudriere-report" {
		if len(os.Args) != 3 {
			os.Exit(64)
		}
		if err := build.Publish(os.Args[1], os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "poudriere-report:", err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	var code int
	var err error
	if filepath.Base(os.Args[0]) == "poudriered" {
		code, err = cli.Daemon(ctx, os.Args[1:])
	} else {
		code, err = cli.Run(ctx, os.Args[1:])
	}
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "poudriere:", err)
	}
	os.Exit(code)
}
