package registry

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/murasame29/image-updater/internal/model"
)

type stubDecoder struct {
	event model.ImagePushEvent
	err   error
}

func (s stubDecoder) Decode([]byte) (model.ImagePushEvent, error) { return s.event, s.err }

func TestDecoderChainSkipsDecodersThatDoNotRecognizeThePayload(t *testing.T) {
	want := model.ImagePushEvent{Tag: "1"}
	chain := DecoderChain{
		stubDecoder{err: model.ErrPayloadNotRecognized},
		stubDecoder{event: want},
		stubDecoder{err: errors.New("must not be reached")},
	}

	got, err := chain.Decode(nil)

	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestDecoderChainStopsAtTheFirstFinalError(t *testing.T) {
	chain := DecoderChain{
		stubDecoder{err: model.ErrEventIgnored},
		stubDecoder{event: model.ImagePushEvent{Tag: "1"}},
	}

	_, err := chain.Decode(nil)

	require.ErrorIs(t, err, model.ErrEventIgnored)
}

func TestDecoderChainReportsAnUnknownPayload(t *testing.T) {
	_, err := DecoderChain{stubDecoder{err: model.ErrPayloadNotRecognized}}.Decode(nil)

	require.ErrorIs(t, err, model.ErrPayloadNotRecognized)
}
