package ghcr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/murasame29/image-updater/internal/model"
)

const (
	tokenURL = "https://ghcr.io/token"

	// tokenTTL bounds how long a pull token is reused. GHCR does not report an
	// expiry in the response, and events are far apart compared to this.
	tokenTTL = time.Minute

	tokenTimeout  = 30 * time.Second
	maxTokenBytes = 64 << 10
)

// Authenticator exchanges a personal access token for a short lived GHCR pull
// token. Without a personal access token it asks for an anonymous token, which
// is enough for a public package.
//
// GHCR does not accept GitHub App installation tokens, so a classic personal
// access token with read:packages is the only credential that reads a private
// package.
type Authenticator struct {
	username string
	token    string
	endpoint string
	client   *http.Client
	now      func() time.Time

	mu    sync.Mutex
	cache map[string]cachedToken
}

type cachedToken struct {
	value     string
	expiresAt time.Time
}

// Option tunes an Authenticator.
type Option func(*Authenticator)

// WithEndpoint replaces the token endpoint. Only tests should need it.
func WithEndpoint(endpoint string) Option {
	return func(a *Authenticator) {
		if endpoint != "" {
			a.endpoint = endpoint
		}
	}
}

// WithHTTPClient replaces the HTTP client used for the token exchange.
func WithHTTPClient(client *http.Client) Option {
	return func(a *Authenticator) {
		if client != nil {
			a.client = client
		}
	}
}

// NewAuthenticator builds an authenticator. An empty token selects anonymous
// access. username may be any non empty string for a personal access token, so
// an empty one is replaced with a placeholder.
func NewAuthenticator(username, token string, opts ...Option) *Authenticator {
	if username == "" {
		username = "image-updater"
	}

	a := &Authenticator{
		username: username,
		token:    token,
		endpoint: tokenURL,
		client:   &http.Client{Timeout: tokenTimeout},
		now:      time.Now,
		cache:    map[string]cachedToken{},
	}
	for _, opt := range opts {
		opt(a)
	}

	return a
}

// AuthHeader returns a bearer header that can pull the repository of ref.
func (a *Authenticator) AuthHeader(ctx context.Context, ref model.ImageReference) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if cached, ok := a.cache[ref.Repository]; ok && a.now().Before(cached.expiresAt) {
		return "Bearer " + cached.value, nil
	}

	token, err := a.exchange(ctx, ref.Repository)
	if err != nil {
		return "", err
	}

	a.cache[ref.Repository] = cachedToken{value: token, expiresAt: a.now().Add(tokenTTL)}

	return "Bearer " + token, nil
}

func (a *Authenticator) exchange(ctx context.Context, repository string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()

	query := url.Values{}
	query.Set("service", Host)
	query.Set("scope", "repository:"+repository+":pull")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return "", fmt.Errorf("failed to build the GHCR token request: %w", err)
	}
	if a.token != "" {
		req.SetBasicAuth(a.username, a.token)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to get a GHCR token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxTokenBytes))
		return "", fmt.Errorf("the GHCR token endpoint returned %s", resp.Status)
	}

	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenBytes)).Decode(&body); err != nil {
		return "", fmt.Errorf("failed to read the GHCR token response: %w", err)
	}
	if body.Token == "" {
		return "", errors.New("the GHCR token response carries no token")
	}

	return body.Token, nil
}
