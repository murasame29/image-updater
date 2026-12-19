package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/murasame29/image-updater/internal/infrastructure/registry/ghcr"
	"github.com/murasame29/image-updater/internal/model"
)

const secret = "s3cret"

const payload = `{"action":"published","registry_package":{"package_type":"container","package_version":{"package_url":"ghcr.io/org/app:1.0.0"}}}`

type recorder struct {
	mu     sync.Mutex
	events []model.ImagePushEvent
	errs   []error
	calls  int
	done   chan struct{}
}

func newRecorder(errs ...error) *recorder {
	return &recorder{errs: errs, done: make(chan struct{}, 16)}
}

func (r *recorder) Handle(_ context.Context, event model.ImagePushEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.calls++
	r.events = append(r.events, event)
	defer func() { r.done <- struct{}{} }()

	if len(r.errs) >= r.calls {
		return r.errs[r.calls-1]
	}

	return nil
}

func (r *recorder) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.calls
}

func sign(body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))

	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func start(t *testing.T, handler model.EventHandler) string {
	t.Helper()

	source, err := NewSource(ghcr.Decoder{}, Config{Addr: "127.0.0.1:0", Secret: secret, RetryBackoff: time.Millisecond})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	go func() { finished <- source.Run(ctx, handler) }()

	select {
	case <-source.ready:
	case err := <-finished:
		t.Fatalf("the source stopped early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the source did not start")
	}

	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-finished)
	})

	return "http://" + source.addr.String()
}

func post(t *testing.T, url, event, body, signature string) *http.Response {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+defaultPath, bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set(headerEvent, event)
	if signature != "" {
		req.Header.Set(headerSignature, signature)
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	return resp
}

func waitHandled(t *testing.T, r *recorder) {
	t.Helper()

	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was not called")
	}
}

func TestDeliversASignedRegistryPackageEvent(t *testing.T) {
	rec := newRecorder()
	url := start(t, rec)

	resp := post(t, url, eventPackage, payload, sign(payload))
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	waitHandled(t, rec)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Len(t, rec.events, 1)
	assert.Equal(t, "ghcr.io/org/app:1.0.0", rec.events[0].Reference().String())
}

func TestRejectsABadSignature(t *testing.T) {
	rec := newRecorder()
	url := start(t, rec)

	for name, signature := range map[string]string{
		"missing":   "",
		"wrong":     sign("other"),
		"no prefix": hex.EncodeToString([]byte("x")),
		"not hex":   "sha256=zz",
	} {
		t.Run(name, func(t *testing.T) {
			resp := post(t, url, eventPackage, payload, signature)
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		})
	}

	assert.Zero(t, rec.callCount())
}

func TestAnswersPingAndIgnoresOtherEvents(t *testing.T) {
	rec := newRecorder()
	url := start(t, rec)

	assert.Equal(t, http.StatusOK, post(t, url, eventPing, `{}`, sign(`{}`)).StatusCode)
	assert.Equal(t, http.StatusAccepted, post(t, url, "push", `{}`, sign(`{}`)).StatusCode)

	ignored := `{"action":"deleted","registry_package":{"package_type":"container"}}`
	assert.Equal(t, http.StatusAccepted, post(t, url, eventPackage, ignored, sign(ignored)).StatusCode)

	assert.Zero(t, rec.callCount())
}

func TestRejectsAnUnreadablePayload(t *testing.T) {
	url := start(t, newRecorder())

	assert.Equal(t, http.StatusBadRequest, post(t, url, eventPackage, `{`, sign(`{`)).StatusCode)
}

func TestRetriesARetryableFailure(t *testing.T) {
	rec := newRecorder(model.Retryable(errors.New("boom")), nil)
	url := start(t, rec)

	require.Equal(t, http.StatusAccepted, post(t, url, eventPackage, payload, sign(payload)).StatusCode)

	waitHandled(t, rec)
	waitHandled(t, rec)
	assert.Equal(t, 2, rec.callCount())
}

func TestDoesNotRetryATerminalFailure(t *testing.T) {
	rec := newRecorder(model.ErrNoDifference)
	url := start(t, rec)

	require.Equal(t, http.StatusAccepted, post(t, url, eventPackage, payload, sign(payload)).StatusCode)

	waitHandled(t, rec)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 1, rec.callCount())
}

func TestNewSourceValidatesItsConfiguration(t *testing.T) {
	_, err := NewSource(ghcr.Decoder{}, Config{})
	require.Error(t, err, "a webhook without a secret accepts anything")

	_, err = NewSource(nil, Config{Secret: secret})
	require.Error(t, err)

	_, err = NewSource(ghcr.Decoder{}, Config{Secret: secret, Path: "hook"})
	require.Error(t, err)
}
