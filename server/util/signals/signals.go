// SPDX-License-Identifier: MPL-2.0

package signals

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func HandleInterrupt(onInterrupt func(context.Context)) {
	// Wait for interrupt or SIGTERM signal to gracefully shutdown the server with a timeout of 10 seconds.
	ctx, stopInterruptNotify := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	<-ctx.Done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	onInterrupt(ctx)
	cancel()
	stopInterruptNotify()
}
