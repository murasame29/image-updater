// Package eventsource combines event sources.
package eventsource

import (
	"context"
	"errors"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/murasame29/image-updater/internal/model"
)

// Multi runs several event sources side by side and feeds one handler.
//
// If one source fails, the others are stopped and the first error is returned,
// so the process restarts instead of running with half of its transports.
type Multi []model.EventSource

var _ model.EventSource = Multi(nil)

// Name joins the names of the sources.
func (m Multi) Name() string {
	names := make([]string, len(m))
	for i, source := range m {
		names[i] = source.Name()
	}

	return strings.Join(names, "+")
}

// Run starts every source and waits for all of them.
func (m Multi) Run(ctx context.Context, handler model.EventHandler) error {
	if len(m) == 0 {
		return errors.New("eventsource: no event source is configured")
	}

	group, ctx := errgroup.WithContext(ctx)
	for _, source := range m {
		group.Go(func() error { return source.Run(ctx, handler) })
	}

	return group.Wait()
}
