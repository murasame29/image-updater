package registry

import (
	"errors"
	"fmt"

	"github.com/murasame29/image-updater/internal/model"
)

// DecoderChain tries decoders in order until one recognizes the payload.
//
// It lets one transport carry the events of several registries, e.g. one SQS
// queue holding both EventBridge ECR events and GitHub registry_package
// webhooks. A decoder that does not know the schema reports
// model.ErrPayloadNotRecognized; any other outcome is final.
type DecoderChain []model.EventDecoder

var _ model.EventDecoder = DecoderChain(nil)

// Decode hands payload to the first decoder that recognizes it.
func (c DecoderChain) Decode(payload []byte) (model.ImagePushEvent, error) {
	for _, decoder := range c {
		event, err := decoder.Decode(payload)
		if errors.Is(err, model.ErrPayloadNotRecognized) {
			continue
		}

		return event, err
	}

	return model.ImagePushEvent{}, fmt.Errorf("%w: no decoder knows the payload", model.ErrPayloadNotRecognized)
}
