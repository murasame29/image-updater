package ecr

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"

	"github.com/murasame29/image-updater/internal/model"
)

const (
	// tokenAPITimeout caps the token exchange.
	tokenAPITimeout = 30 * time.Second

	// tokenSkew refreshes the token before it actually expires, so a request
	// that starts just before expiry still carries a valid token.
	tokenSkew = 5 * time.Minute

	// tokenFallbackTTL is used when the API does not report an expiry. ECR
	// tokens live for 12 hours, so this is comfortably inside that.
	tokenFallbackTTL = time.Hour
)

// TokenAPI is the ECR call the authenticator needs.
type TokenAPI interface {
	GetAuthorizationToken(ctx context.Context, params *ecr.GetAuthorizationTokenInput, optFns ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error)
}

// TokenAPIFactory returns the client that issues tokens for the registry of
// account in region.
//
// An ECR token only works in the region that issued it, and reading another
// account's repositories needs credentials of that account unless every
// repository carries a policy for the caller, so one client cannot serve every
// registry.
type TokenAPIFactory func(account, region string) TokenAPI

type cachedToken struct {
	token     string
	expiresAt time.Time
}

// Authenticator exchanges AWS credentials for an ECR authorization token per
// registry and reuses it until it is close to expiry, so a burst of pushes does
// not turn into a burst of GetAuthorizationToken calls.
type Authenticator struct {
	apis TokenAPIFactory
	now  func() time.Time

	mu     sync.Mutex
	tokens map[string]cachedToken
}

// NewAuthenticator builds an authenticator that asks apis for the client of
// each registry.
func NewAuthenticator(apis TokenAPIFactory) *Authenticator {
	return &Authenticator{apis: apis, now: time.Now, tokens: make(map[string]cachedToken)}
}

// AuthHeader returns the Authorization header value for the registry of ref.
// ECR scopes the token by IAM, not by repository, so only the host matters.
func (a *Authenticator) AuthHeader(ctx context.Context, ref model.ImageReference) (string, error) {
	account, region, err := parseHost(ref.Host)
	if err != nil {
		return "", err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if cached, ok := a.tokens[ref.Host]; ok && a.now().Before(cached.expiresAt) {
		return basic(cached.token), nil
	}

	ctx, cancel := context.WithTimeout(ctx, tokenAPITimeout)
	defer cancel()

	output, err := a.apis(account, region).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return "", fmt.Errorf("failed to get an ECR authorization token for %s: %w", ref.Host, err)
	}

	if len(output.AuthorizationData) == 0 || output.AuthorizationData[0].AuthorizationToken == nil {
		return "", fmt.Errorf("ECR returned no authorization data for %s", ref.Host)
	}

	cached := cachedToken{
		token:     aws.ToString(output.AuthorizationData[0].AuthorizationToken),
		expiresAt: a.now().Add(tokenFallbackTTL),
	}
	if expiry := output.AuthorizationData[0].ExpiresAt; expiry != nil {
		cached.expiresAt = expiry.Add(-tokenSkew)
	}
	a.tokens[ref.Host] = cached

	return basic(cached.token), nil
}

// parseHost is the inverse of Host.
func parseHost(host string) (account, region string, err error) {
	parts := strings.Split(host, ".")
	if len(parts) != 6 || parts[0] == "" || parts[1] != "dkr" || parts[2] != "ecr" || parts[3] == "" ||
		parts[4] != "amazonaws" || parts[5] != "com" {
		return "", "", fmt.Errorf("%q is not an ECR registry host", host)
	}

	return parts[0], parts[3], nil
}

// basic builds the header value. The ECR token is already the base64 of
// "AWS:<password>", which is exactly what basic auth expects.
func basic(token string) string { return "Basic " + token }
