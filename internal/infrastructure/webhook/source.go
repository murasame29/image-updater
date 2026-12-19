// Package webhook receives image push events as GitHub webhooks over HTTP.
//
// It is the transport for deployments that have no SQS queue: GitHub calls the
// server directly. The request is verified, decoded and queued in memory, and
// the response is sent before the update runs, because an update clones a
// repository and GitHub gives up on a webhook after ten seconds.
//
// The in memory queue is not durable. An event that is queued when the process
// stops, or that keeps failing with a retryable error, is lost. SQS is the
// transport to use when no event may be lost.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/murasame29/image-updater/internal/model"
)

const (
	defaultAddr      = ":8080"
	defaultPath      = "/webhook/github"
	defaultQueueSize = 100
	defaultWorkers   = 10

	// maxBodyBytes caps a payload. GitHub itself caps webhooks at 25 MB, but a
	// registry_package event is a few kilobytes.
	maxBodyBytes = 1 << 20

	headerEvent     = "X-GitHub-Event"
	headerSignature = "X-Hub-Signature-256"
	headerDelivery  = "X-GitHub-Delivery"
	eventPackage    = "registry_package"
	eventPing       = "ping"
	signaturePrefix = "sha256="

	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	idleTimeout       = 60 * time.Second

	// retryAttempts is how many times a retryable failure is tried in total.
	retryAttempts = 3
)

// Config tunes the webhook server.
type Config struct {
	// Addr is the listen address, e.g. ":8080".
	Addr string
	// Path is the URL path GitHub posts to.
	Path string
	// Secret is the webhook secret GitHub signs the payload with.
	Secret string
	// QueueSize is how many accepted events may wait for a worker.
	QueueSize int
	// Workers is how many events are handled at once.
	Workers int
	// RetryBackoff is the pause before the first retry; it doubles each time.
	RetryBackoff time.Duration
}

func (c *Config) applyDefaults() {
	if c.Addr == "" {
		c.Addr = defaultAddr
	}
	if c.Path == "" {
		c.Path = defaultPath
	}
	if c.QueueSize <= 0 {
		c.QueueSize = defaultQueueSize
	}
	if c.Workers <= 0 {
		c.Workers = defaultWorkers
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = 5 * time.Second
	}
}

// Source serves a webhook endpoint and delivers the events it accepts.
type Source struct {
	decoder model.EventDecoder
	cfg     Config

	// ready is closed once the listener is bound; tests read the address then.
	ready chan struct{}
	addr  net.Addr
}

var _ model.EventSource = (*Source)(nil)

// NewSource builds a source that decodes the payloads it accepts with decoder.
func NewSource(decoder model.EventDecoder, cfg Config) (*Source, error) {
	if decoder == nil {
		return nil, errors.New("webhook: event decoder is nil")
	}
	if cfg.Secret == "" {
		return nil, errors.New("webhook: secret is empty")
	}
	if cfg.QueueSize < 0 || cfg.Workers < 0 || cfg.RetryBackoff < 0 {
		return nil, errors.New("webhook: numeric configuration must not be negative")
	}
	cfg.applyDefaults()
	if !strings.HasPrefix(cfg.Path, "/") {
		return nil, fmt.Errorf("webhook: path has to start with a slash, got %q", cfg.Path)
	}

	return &Source{decoder: decoder, cfg: cfg, ready: make(chan struct{})}, nil
}

// Name identifies the source in logs.
func (s *Source) Name() string { return "webhook" }

// Run serves the endpoint until ctx is cancelled, then drains the queued events.
func (s *Source) Run(ctx context.Context, handler model.EventHandler) error {
	if handler == nil {
		return errors.New("webhook: event handler is nil")
	}

	listener, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("webhook: failed to listen on %s: %w", s.cfg.Addr, err)
	}
	s.addr = listener.Addr()
	close(s.ready)

	queue := make(chan model.ImagePushEvent, s.cfg.QueueSize)

	var workers sync.WaitGroup
	for range s.cfg.Workers {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for event := range queue {
				s.handle(ctx, handler, event)
			}
		}()
	}

	mux := http.NewServeMux()
	mux.Handle("POST "+s.cfg.Path, s.receiver(queue))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}

	slog.InfoContext(ctx, "listening for image push events",
		slog.String("event_source", s.Name()),
		slog.String("server.address", s.addr.String()),
		slog.String("url.path", s.cfg.Path),
	)

	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-serveErr:
	}

	// No new request can enqueue once Shutdown returns, so the queue is safe to
	// close and the workers finish what was accepted.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && runErr == nil {
		runErr = fmt.Errorf("webhook: failed to shut the server down: %w", err)
	}
	close(queue)
	workers.Wait()

	if errors.Is(runErr, http.ErrServerClosed) {
		runErr = nil
	}

	return runErr
}

func (s *Source) receiver(queue chan<- model.ImagePushEvent) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		delivery := r.Header.Get(headerDelivery)

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			http.Error(w, "payload too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}

		if !validSignature(s.cfg.Secret, body, r.Header.Get(headerSignature)) {
			slog.WarnContext(ctx, "rejected a webhook with a bad signature", slog.String("github.delivery", delivery))
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}

		switch r.Header.Get(headerEvent) {
		case eventPing:
			w.WriteHeader(http.StatusOK)
			return
		case eventPackage:
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}

		event, err := s.decoder.Decode(body)
		if err != nil {
			if errors.Is(err, model.ErrEventIgnored) || errors.Is(err, model.ErrPayloadNotRecognized) {
				slog.DebugContext(ctx, "skipping webhook",
					slog.String("github.delivery", delivery),
					slog.String("reason", err.Error()),
				)
				w.WriteHeader(http.StatusAccepted)
				return
			}

			slog.ErrorContext(ctx, "failed to decode webhook",
				slog.String("github.delivery", delivery),
				slog.String("error.message", err.Error()),
			)
			http.Error(w, "unreadable payload", http.StatusBadRequest)
			return
		}

		select {
		case queue <- event:
			w.WriteHeader(http.StatusAccepted)
		default:
			// Answering 503 shows the failed delivery in GitHub, where it can be
			// redelivered once the backlog is gone.
			slog.ErrorContext(ctx, "webhook queue is full, rejecting the delivery",
				slog.String("github.delivery", delivery),
				slog.Any("event", event),
			)
			http.Error(w, "queue is full", http.StatusServiceUnavailable)
		}
	})
}

// handle runs one event. A retryable failure is retried in process, because
// there is no broker to redeliver it.
func (s *Source) handle(ctx context.Context, handler model.EventHandler, event model.ImagePushEvent) {
	backoff := s.cfg.RetryBackoff
	// A shutdown must not abort an update that is already running, so the work
	// itself ignores cancellation and only the wait between retries honours it.
	work := context.WithoutCancel(ctx)

	for attempt := 1; ; attempt++ {
		err := handler.Handle(work, event)
		if err == nil {
			slog.DebugContext(ctx, "webhook event processed", slog.Any("event", event))
			return
		}

		if !model.IsRetryable(err) {
			slog.WarnContext(ctx, "update not applied",
				slog.Any("event", event),
				slog.String("error.message", err.Error()),
			)
			return
		}

		if attempt >= retryAttempts {
			slog.ErrorContext(ctx, "update failed, giving up",
				slog.Any("event", event),
				slog.Int("attempts", attempt),
				slog.String("error.message", err.Error()),
			)
			return
		}

		slog.ErrorContext(ctx, "update failed, retrying",
			slog.Any("event", event),
			slog.Int("attempt", attempt),
			slog.String("error.message", err.Error()),
		)

		select {
		case <-time.After(backoff):
			backoff *= 2
		case <-ctx.Done():
			return
		}
	}
}

// validSignature checks the X-Hub-Signature-256 header in constant time.
func validSignature(secret string, body []byte, header string) bool {
	hexSum, ok := strings.CutPrefix(header, signaturePrefix)
	if !ok {
		return false
	}

	got, err := hex.DecodeString(hexSum)
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)

	return hmac.Equal(got, mac.Sum(nil))
}
