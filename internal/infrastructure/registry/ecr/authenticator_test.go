package ecr

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/murasame29/image-updater/internal/model"
)

// fakeTokenAPI counts the calls so the caching can be observed.
type fakeTokenAPI struct {
	calls     int
	token     string
	expiresAt *time.Time
	err       error
}

func (f *fakeTokenAPI) GetAuthorizationToken(context.Context, *ecr.GetAuthorizationTokenInput, ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.token == "" {
		return &ecr.GetAuthorizationTokenOutput{}, nil
	}

	return &ecr.GetAuthorizationTokenOutput{
		AuthorizationData: []types.AuthorizationData{
			{AuthorizationToken: aws.String(f.token), ExpiresAt: f.expiresAt},
		},
	}, nil
}

// single serves every registry from one client.
func single(api TokenAPI) TokenAPIFactory {
	return func(string, string) TokenAPI { return api }
}

var testRef = model.ImageReference{Host: Host("123456789012", "ap-northeast-1"), Repository: "apps/api"}

func TestAuthenticator_AuthHeader(t *testing.T) {
	t.Parallel()

	expiry := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	api := &fakeTokenAPI{token: "QVdTOnBhc3N3b3Jk", expiresAt: &expiry}

	now := time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC)
	auth := NewAuthenticator(single(api))
	auth.now = func() time.Time { return now }

	header, err := auth.AuthHeader(context.Background(), testRef)
	require.NoError(t, err)
	assert.Equal(t, "Basic QVdTOnBhc3N3b3Jk", header)
	assert.Equal(t, 1, api.calls)

	// A second lookup inside the validity window reuses the token.
	_, err = auth.AuthHeader(context.Background(), testRef)
	require.NoError(t, err)
	assert.Equal(t, 1, api.calls, "the cached token has to be reused")

	// Past the expiry minus the safety margin, a new token is fetched.
	now = expiry.Add(-tokenSkew)
	_, err = auth.AuthHeader(context.Background(), testRef)
	require.NoError(t, err)
	assert.Equal(t, 2, api.calls, "an expiring token has to be refreshed")
}

func TestAuthenticator_AuthHeaderFallsBackToATTL(t *testing.T) {
	t.Parallel()

	api := &fakeTokenAPI{token: "dG9rZW4="}

	now := time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC)
	auth := NewAuthenticator(single(api))
	auth.now = func() time.Time { return now }

	_, err := auth.AuthHeader(context.Background(), testRef)
	require.NoError(t, err)

	now = now.Add(tokenFallbackTTL)
	_, err = auth.AuthHeader(context.Background(), testRef)
	require.NoError(t, err)
	assert.Equal(t, 2, api.calls)
}

func TestAuthenticator_AuthHeaderFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		api     *fakeTokenAPI
		wantErr string
	}{
		{
			name:    "API がエラーを返したら伝播する",
			api:     &fakeTokenAPI{err: errors.New("access denied")},
			wantErr: "failed to get an ECR authorization token",
		},
		{
			name:    "認証データが空ならエラー",
			api:     &fakeTokenAPI{},
			wantErr: "no authorization data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := NewAuthenticator(single(tt.api)).AuthHeader(context.Background(), testRef)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestAuthenticator_AuthHeaderPerRegistry(t *testing.T) {
	t.Parallel()

	tokyo := &fakeTokenAPI{token: "dG9reW8="}
	oregon := &fakeTokenAPI{token: "b3JlZ29u"}
	other := &fakeTokenAPI{token: "b3RoZXI="}
	apis := map[string]*fakeTokenAPI{
		"123456789012/ap-northeast-1": tokyo,
		"123456789012/us-west-2":      oregon,
		"210987654321/ap-northeast-1": other,
	}
	auth := NewAuthenticator(func(account, region string) TokenAPI { return apis[account+"/"+region] })

	for _, tt := range []struct {
		account, region, want string
	}{
		{"123456789012", "ap-northeast-1", "Basic dG9reW8="},
		{"123456789012", "us-west-2", "Basic b3JlZ29u"},
		{"210987654321", "ap-northeast-1", "Basic b3RoZXI="},
		{"123456789012", "ap-northeast-1", "Basic dG9reW8="},
	} {
		header, err := auth.AuthHeader(context.Background(), model.ImageReference{Host: Host(tt.account, tt.region)})
		require.NoError(t, err)
		assert.Equal(t, tt.want, header, "%s/%s", tt.account, tt.region)
	}

	assert.Equal(t, 1, tokyo.calls, "a registry token has to be cached per host")
	assert.Equal(t, 1, oregon.calls)
	assert.Equal(t, 1, other.calls)
}

func TestAuthenticator_AuthHeaderRejectsNonECRHost(t *testing.T) {
	t.Parallel()

	api := &fakeTokenAPI{token: "dG9rZW4="}
	for _, host := range []string{"", "ghcr.io", "123456789012.dkr.ecr.ap-northeast-1.amazonaws.com.cn", ".dkr.ecr.ap-northeast-1.amazonaws.com"} {
		_, err := NewAuthenticator(single(api)).AuthHeader(context.Background(), model.ImageReference{Host: host})
		require.Error(t, err, host)
	}
	assert.Zero(t, api.calls)
}
