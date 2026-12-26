package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func (b buildOptions) watchInfo(parent context.Context, root, url string) func() {
	ctx, cancel := context.WithCancel(parent)
	requests := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(requests, syscall.SIGINFO)
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-requests:
				b.printProgress(ctx, root, url, os.Stderr)
			}
		}
	}()
	return func() { signal.Stop(requests); cancel(); <-done }
}
