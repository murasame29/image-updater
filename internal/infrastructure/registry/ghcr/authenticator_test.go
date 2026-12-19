package ghcr

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/murasame29/image-updater/internal/model"
)

var testRef = model.ImageReference{Kind: Kind, Host: Host, Repository: "org/app", Tag: "1"}

func tokenServer(t *testing.T, calls *atomic.Int32, status int) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "ghcr.io", r.URL.Query().Get("service"))
		assert.Equal(t, "repository:org/app:pull", r.URL.Query().Get("scope"))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"token":"pull-token"}`))
	}))
	t.Cleanup(server.Close)

	return server
}

func TestAuthHeaderSendsThePersonalAccessToken(t *testing.T) {
	var calls atomic.Int32
	var user, password string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		user, password, _ = r.BasicAuth()
		_, _ = w.Write([]byte(`{"token":"pull-token"}`))
	}))
	t.Cleanup(server.Close)

	auth := NewAuthenticator("bot", "ghp_secret", WithEndpoint(server.URL))
	header, err := auth.AuthHeader(t.Context(), testRef)

	require.NoError(t, err)
	assert.Equal(t, "Bearer pull-token", header)
	assert.Equal(t, "bot", user)
	assert.Equal(t, "ghp_secret", password)
}

func TestAuthHeaderIsAnonymousWithoutAToken(t *testing.T) {
	var hasAuth bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _, hasAuth = r.BasicAuth()
		_, _ = w.Write([]byte(`{"token":"anon"}`))
	}))
	t.Cleanup(server.Close)

	header, err := NewAuthenticator("", "", WithEndpoint(server.URL)).AuthHeader(t.Context(), testRef)

	require.NoError(t, err)
	assert.Equal(t, "Bearer anon", header)
	assert.False(t, hasAuth)
}

func TestAuthHeaderReusesTheTokenUntilItExpires(t *testing.T) {
	var calls atomic.Int32
	server := tokenServer(t, &calls, http.StatusOK)

	now := time.Now()
	auth := NewAuthenticator("", "", WithEndpoint(server.URL))
	auth.now = func() time.Time { return now }

	for range 3 {
		_, err := auth.AuthHeader(t.Context(), testRef)
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), calls.Load())

	now = now.Add(tokenTTL + time.Second)
	_, err := auth.AuthHeader(t.Context(), testRef)
	require.NoError(t, err)
	assert.Equal(t, int32(2), calls.Load())
}

func TestAuthHeaderReportsAFailedExchange(t *testing.T) {
	var calls atomic.Int32
	server := tokenServer(t, &calls, http.StatusUnauthorized)

	_, err := NewAuthenticator("", "bad", WithEndpoint(server.URL)).AuthHeader(t.Context(), testRef)

	require.ErrorContains(t, err, "401")
	assert.NotContains(t, err.Error(), "bad")
}

func TestAuthHeaderRejectsAnEmptyToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)

	_, err := NewAuthenticator("", "", WithEndpoint(server.URL)).AuthHeader(t.Context(), testRef)

	require.Error(t, err)
}
