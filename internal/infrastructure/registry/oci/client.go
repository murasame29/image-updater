// Package oci reads image metadata over the OCI distribution API.
//
// Every registry this app has to support (ECR today, Artifact Registry, Harbor
// and GHCR later) serves the same `/v2/` API. What differs is authentication, so
// that is the only part injected: a registry adapter provides an Authenticator
// and reuses this client for the rest.
package oci

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/murasame29/image-updater/internal/model"
)

const (
	mediaTypeDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	mediaTypeDockerIndex    = "application/vnd.docker.distribution.manifest.list.v2+json"
	mediaTypeOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeOCIIndex       = "application/vnd.oci.image.index.v1+json"

	// unknownPlatform marks the attestation manifests buildx adds to an index.
	// They carry no image config, so they are never the manifest to read.
	unknownPlatform = "unknown"

	preferredOS           = "linux"
	preferredArchitecture = "amd64"

	defaultScheme  = "https"
	defaultTimeout = 30 * time.Second

	// maxBlobSize caps manifests and config blobs. maxErrorBodyDrain lets the
	// HTTP transport reuse connections for ordinary error responses without
	// accepting an unbounded body from a misbehaving registry.
	maxBlobSize       = 4 << 20
	maxErrorBodyDrain = 32 << 10
)

var errDecodeResponse = errors.New("decode registry response")

// Authenticator supplies the value of the Authorization header for a registry.
//
// ECR exchanges IAM credentials for a basic token, Harbor uses a robot account,
// GHCR and Artifact Registry use bearer tokens.
type Authenticator interface {
	AuthHeader(ctx context.Context, ref model.ImageReference) (string, error)
}

// Client resolves image metadata against an OCI distribution registry.
type Client struct {
	auth       Authenticator
	httpClient *http.Client
	scheme     string
	timeout    time.Duration
}

// Option tunes a Client.
type Option func(*Client)

// WithHTTPClient replaces the HTTP client used for registry calls.
func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Client) {
		if httpClient != nil {
			c.httpClient = httpClient
		}
	}
}

// WithScheme replaces the URL scheme. Only tests should need it.
func WithScheme(scheme string) Option {
	return func(c *Client) {
		if scheme != "" {
			c.scheme = scheme
		}
	}
}

// WithTimeout replaces the per request timeout.
func WithTimeout(timeout time.Duration) Option {
	return func(c *Client) {
		if timeout > 0 {
			c.timeout = timeout
		}
	}
}

var (
	_ model.MetadataResolver = (*Client)(nil)
	_ model.DigestResolver   = (*Client)(nil)
)

// NewClient builds a client that authenticates with auth.
func NewClient(auth Authenticator, opts ...Option) *Client {
	client := &Client{
		auth:    auth,
		scheme:  defaultScheme,
		timeout: defaultTimeout,
	}

	for _, opt := range opts {
		opt(client)
	}

	if client.httpClient == nil {
		client.httpClient = &http.Client{Timeout: client.timeout}
	}

	return client
}

// Resolve reads the labels and the size of ref.
//
// A multi platform image is followed one level down to the manifest of the
// preferred platform, because only a real image manifest carries a config blob.
//
// Returns:
//
//	The metadata, or an error when the image cannot be read.
func (c *Client) Resolve(ctx context.Context, ref model.ImageReference) (model.ImageMetadata, error) {
	if err := validateReference(ref); err != nil {
		return model.ImageMetadata{}, err
	}

	header, err := c.auth.AuthHeader(ctx, ref)
	if err != nil {
		return model.ImageMetadata{}, fmt.Errorf("failed to authenticate against %s: %w", ref.Host, err)
	}

	manifest, err := c.manifest(ctx, ref, header, ref.ManifestReference())
	if err != nil {
		return model.ImageMetadata{}, err
	}

	if digest, isIndex := manifest.imageDigest(); isIndex {
		if err := validateDigest(digest); err != nil {
			return model.ImageMetadata{}, err
		}
		slog.DebugContext(ctx, "following image index", "image", ref, "manifest.digest", digest)
		if manifest, err = c.manifest(ctx, ref, header, digest); err != nil {
			return model.ImageMetadata{}, err
		}
	}

	if manifest.Config.Digest == "" {
		return model.ImageMetadata{}, fmt.Errorf("manifest of %s carries no config descriptor", ref)
	}

	config, err := c.imageConfig(ctx, ref, header, manifest.Config.Digest)
	if err != nil {
		return model.ImageMetadata{}, err
	}

	labels := config.Config.Labels
	if labels == nil {
		labels = map[string]string{}
	}

	return model.ImageMetadata{
		Labels:    labels,
		URI:       ref.String(),
		SizeBytes: manifest.size(),
	}, nil
}

// ResolveDigest returns the digest of the manifest ref's tag points at, computed
// from the bytes the registry serves.
//
// Returns:
//
//	The digest, ErrImageNotVerified when the registry has no such tag, or an
//	error when the registry cannot be read.
func (c *Client) ResolveDigest(ctx context.Context, ref model.ImageReference) (string, error) {
	if err := validateReference(ref); err != nil {
		return "", err
	}

	header, err := c.auth.AuthHeader(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("failed to authenticate against %s: %w", ref.Host, err)
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	url := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", c.scheme, ref.Host, ref.Repository, ref.Tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("failed to build the request: %w", err)
	}
	req.Header.Set("Authorization", header)
	req.Header.Set("Accept", strings.Join([]string{
		mediaTypeOCIManifest,
		mediaTypeOCIIndex,
		mediaTypeDockerManifest,
		mediaTypeDockerIndex,
	}, ", "))

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("%w: %s does not exist", model.ErrImageNotVerified, ref)
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.CopyN(io.Discard, resp.Body, maxErrorBodyDrain)
		return "", fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	hash := sha256.New()
	copied, err := io.Copy(hash, io.LimitReader(resp.Body, maxBlobSize+1))
	if err != nil {
		return "", fmt.Errorf("failed to read the manifest of %s: %w", ref, err)
	}
	if copied > maxBlobSize {
		return "", fmt.Errorf("registry response exceeds the %d byte limit", maxBlobSize)
	}

	return fmt.Sprintf("sha256:%x", hash.Sum(nil)), nil
}

// manifest fetches the manifest of ref identified by a tag or a digest.
func (c *Client) manifest(ctx context.Context, ref model.ImageReference, authHeader, reference string) (manifest, error) {
	url := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", c.scheme, ref.Host, ref.Repository, reference)

	var parsed manifest
	err := c.getJSON(ctx, url, authHeader, strings.Join([]string{
		mediaTypeOCIManifest,
		mediaTypeOCIIndex,
		mediaTypeDockerManifest,
		mediaTypeDockerIndex,
	}, ", "), &parsed)
	if err != nil {
		if errors.Is(err, errDecodeResponse) {
			return manifest{}, fmt.Errorf("failed to parse the manifest of %s: %w", ref, err)
		}
		return manifest{}, fmt.Errorf("failed to fetch the manifest of %s: %w", ref, err)
	}

	return parsed, nil
}

// imageConfig fetches and parses the config blob holding the image labels.
func (c *Client) imageConfig(ctx context.Context, ref model.ImageReference, authHeader, digest string) (imageConfig, error) {
	if err := validateDigest(digest); err != nil {
		return imageConfig{}, err
	}

	url := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", c.scheme, ref.Host, ref.Repository, digest)

	var parsed imageConfig
	if err := c.getJSON(ctx, url, authHeader, "*/*", &parsed); err != nil {
		if errors.Is(err, errDecodeResponse) {
			return imageConfig{}, fmt.Errorf("failed to parse the config blob of %s: %w", ref, err)
		}
		return imageConfig{}, fmt.Errorf("failed to fetch the config blob of %s: %w", ref, err)
	}

	return parsed, nil
}

func (c *Client) getJSON(ctx context.Context, url, authHeader, accept string, destination any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("failed to build the request: %w", err)
	}

	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", accept)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.CopyN(io.Discard, resp.Body, maxErrorBodyDrain)
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	limited := &io.LimitedReader{R: resp.Body, N: maxBlobSize + 1}
	decoder := json.NewDecoder(limited)
	if err := decoder.Decode(destination); err != nil {
		_, _ = io.Copy(io.Discard, limited)
		if limited.N == 0 {
			return fmt.Errorf("registry response exceeds the %d byte limit", maxBlobSize)
		}
		return fmt.Errorf("%w: %w", errDecodeResponse, err)
	}

	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		_, _ = io.Copy(io.Discard, limited)
		if limited.N == 0 {
			return fmt.Errorf("registry response exceeds the %d byte limit", maxBlobSize)
		}
		if err == nil {
			return fmt.Errorf("%w: response contains more than one JSON value", errDecodeResponse)
		}
		return fmt.Errorf("%w: %w", errDecodeResponse, err)
	}
	if limited.N == 0 {
		return fmt.Errorf("registry response exceeds the %d byte limit", maxBlobSize)
	}

	return nil
}
