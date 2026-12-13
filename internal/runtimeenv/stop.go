package runtimeenv

import (
	"context"
	"os"
)

// ServiceStop adapts the standalone signal seam. Supervised workers use the
// supplied context directly and never register their own signal handler.
func ServiceStop(stop context.Context, signals func() (<-chan os.Signal, func())) (context.Context, func()) {
	if stop != nil {
		return stop, func() {}
	}
	stop, cancel := context.WithCancel(context.Background())
	ch, release := signals()
	go func() {
		select {
		case <-ch:
			cancel()
		case <-stop.Done():
		}
	}()
	return stop, func() {
		cancel()
		release()
	}
}
