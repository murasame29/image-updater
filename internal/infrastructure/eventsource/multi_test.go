package eventsource

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/murasame29/image-updater/internal/model"
)

type fakeSource struct {
	name string
	run  func(ctx context.Context) error
}

func (f fakeSource) Name() string { return f.name }

func (f fakeSource) Run(ctx context.Context, _ model.EventHandler) error { return f.run(ctx) }

func waitForCancel(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func TestMultiName(t *testing.T) {
	m := Multi{fakeSource{name: "sqs"}, fakeSource{name: "webhook"}}

	assert.Equal(t, "sqs+webhook", m.Name())
}

func TestMultiStopsTheOthersWhenOneFails(t *testing.T) {
	boom := errors.New("boom")
	m := Multi{
		fakeSource{name: "a", run: waitForCancel},
		fakeSource{name: "b", run: func(context.Context) error { return boom }},
	}

	err := m.Run(t.Context(), nil)

	require.ErrorIs(t, err, boom)
}

func TestMultiRunsUntilCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	m := Multi{fakeSource{name: "a", run: waitForCancel}, fakeSource{name: "b", run: waitForCancel}}

	done := make(chan error, 1)
	go func() { done <- m.Run(ctx, nil) }()
	cancel()

	require.NoError(t, <-done)
}

func TestMultiRejectsNoSources(t *testing.T) {
	require.Error(t, Multi{}.Run(t.Context(), nil))
}
