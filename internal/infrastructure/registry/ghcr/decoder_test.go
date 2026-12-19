package ghcr

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/murasame29/image-updater/internal/model"
)

const publishedPayload = `{
  "action": "published",
  "registry_package": {
    "name": "Image-Updater",
    "namespace": "Murasame29",
    "package_type": "CONTAINER",
    "package_version": {
      "version": "sha256:aaa",
      "package_url": "ghcr.io/murasame29/image-updater:1.2.3",
      "updated_at": "2026-12-20T01:02:03Z",
      "container_metadata": {"tag": {"name": "1.2.3", "digest": "sha256:bbb"}}
    }
  }
}`

func TestDecode(t *testing.T) {
	event, err := Decoder{}.Decode([]byte(publishedPayload))
	require.NoError(t, err)

	assert.Equal(t, model.RegistryGHCR, event.Kind)
	assert.Equal(t, "ghcr.io", event.Host)
	assert.Equal(t, "murasame29/image-updater", event.Repository)
	assert.Equal(t, "1.2.3", event.Tag)
	assert.Equal(t, "sha256:bbb", event.Digest)
	assert.False(t, event.OccurredAt.IsZero())
	assert.Equal(t, "ghcr.io/murasame29/image-updater", event.Reference().Name())
}

func TestDecodeFallsBackToNamespaceAndName(t *testing.T) {
	event, err := Decoder{}.Decode([]byte(`{"action":"updated","registry_package":{"name":"app","namespace":"org","package_type":"container","package_version":{"container_metadata":{"tag":{"name":"v1"}}}}}`))
	require.NoError(t, err)

	assert.Equal(t, "org/app", event.Repository)
	assert.Equal(t, "v1", event.Tag)
}

func TestDecodeTakesTheTagFromThePackageURL(t *testing.T) {
	event, err := Decoder{}.Decode([]byte(`{"action":"published","registry_package":{"package_type":"container","package_version":{"package_url":"ghcr.io/org/team/app:v2"}}}`))
	require.NoError(t, err)

	assert.Equal(t, "org/team/app", event.Repository)
	assert.Equal(t, "v2", event.Tag)
}

func TestDecodeIgnoresWhatIsNotATaggedContainerPush(t *testing.T) {
	tests := map[string]string{
		"deleted":       `{"action":"deleted","registry_package":{"package_type":"container","package_version":{"package_url":"ghcr.io/o/a:1"}}}`,
		"npm package":   `{"action":"published","registry_package":{"package_type":"npm","package_version":{"package_url":"x:1"}}}`,
		"untagged":      `{"action":"published","registry_package":{"name":"a","namespace":"o","package_type":"container","package_version":{"version":"sha256:aaa"}}}`,
		"digest only":   `{"action":"published","registry_package":{"package_type":"container","package_version":{"package_url":"ghcr.io/o/a@sha256:aaa"}}}`,
		"no repository": `{"action":"published","registry_package":{"package_type":"container","package_version":{"container_metadata":{"tag":{"name":"1"}}}}}`,
	}

	for name, payload := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Decoder{}.Decode([]byte(payload))
			require.ErrorIs(t, err, model.ErrEventIgnored)
		})
	}
}

func TestDecodeDoesNotRecognizeOtherPayloads(t *testing.T) {
	_, err := Decoder{}.Decode([]byte(`{"detail":{"action-type":"PUSH"}}`))
	require.ErrorIs(t, err, model.ErrPayloadNotRecognized)
}

func TestDecodeRejectsBrokenJSON(t *testing.T) {
	_, err := Decoder{}.Decode([]byte(`{`))
	require.Error(t, err)
	assert.NotErrorIs(t, err, model.ErrEventIgnored)
	assert.NotErrorIs(t, err, model.ErrPayloadNotRecognized)
}
