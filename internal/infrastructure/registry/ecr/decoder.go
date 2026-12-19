// Package ecr adapts Amazon ECR to the registry ports.
//
// Everything ECR specific lives here: the EventBridge payload schema, how a
// registry host is named and how IAM credentials become a registry token.
// Reading the image metadata itself is plain OCI distribution API, so it is
// left to the oci package and shared with every other registry.
package ecr

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/murasame29/image-updater/internal/model"
)

// Kind is the registry kind ECR events and images are tagged with.
const Kind = model.RegistryECR

const (
	actionPush      = "PUSH"
	actionReplicate = "REPLICATE"
	resultSuccess   = "SUCCESS"

	// hostFormat names the registry of an account in a region. Partitions other
	// than aws (GovCloud, China) use a different suffix and are not supported.
	hostFormat = "%s.dkr.ecr.%s.amazonaws.com"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// pushEvent is the EventBridge payload of an "ECR Image Action" push and of an
// "ECR Replication Action". Both carry the same detail fields that matter here;
// the replication event adds source-region and source-account, which are not
// needed because the top-level region already names the registry the image
// arrived in.
type pushEvent struct {
	Account string `json:"account"`
	Region  string `json:"region"`
	Time    string `json:"time"`
	Detail  struct {
		ActionType     string `json:"action-type"`
		Result         string `json:"result"`
		RepositoryName string `json:"repository-name"`
		ImageTag       string `json:"image-tag"`
		ImageDigest    string `json:"image-digest"`
	} `json:"detail"`
}

// Decoder turns an EventBridge ECR payload into a domain event.
type Decoder struct{}

var _ model.EventDecoder = Decoder{}

// Decode parses an EventBridge payload.
//
// A field the payload does not carry is not treated as a rejection, so a rule
// that forwards a narrower event shape keeps working. Only an action or a result
// that is explicitly something other than a successful arrival is skipped.
//
// Returns:
//
//	The event, ErrEventIgnored when the payload is not a successful push or
//	replication, or an error when it cannot be read at all.
func (Decoder) Decode(payload []byte) (model.ImagePushEvent, error) {
	var raw pushEvent
	if err := json.Unmarshal(payload, &raw); err != nil {
		return model.ImagePushEvent{}, fmt.Errorf("failed to unmarshal the ECR event: %w", err)
	}

	if raw.Detail.ActionType != "" && !isArrival(raw.Detail.ActionType) {
		return model.ImagePushEvent{}, fmt.Errorf("%w: action-type is %q", model.ErrEventIgnored, raw.Detail.ActionType)
	}

	if raw.Detail.Result != "" && !strings.EqualFold(raw.Detail.Result, resultSuccess) {
		return model.ImagePushEvent{}, fmt.Errorf("%w: result is %q", model.ErrEventIgnored, raw.Detail.Result)
	}

	repository := strings.Trim(strings.TrimSpace(raw.Detail.RepositoryName), "/")
	tag := strings.TrimSpace(raw.Detail.ImageTag)
	if repository == "" || tag == "" {
		return model.ImagePushEvent{}, fmt.Errorf("%w: the event carries no repository name or image tag", model.ErrEventIgnored)
	}

	if raw.Account == "" || raw.Region == "" {
		return model.ImagePushEvent{}, fmt.Errorf("the ECR event carries no account or region")
	}

	digest := strings.TrimSpace(raw.Detail.ImageDigest)
	if !digestPattern.MatchString(digest) {
		return model.ImagePushEvent{}, fmt.Errorf("the ECR event carries no valid image digest")
	}

	// A malformed timestamp is not worth dropping the event over; the field is
	// only used for logging.
	occurredAt, _ := time.Parse(time.RFC3339, raw.Time)

	return model.ImagePushEvent{
		Kind:       Kind,
		Host:       Host(raw.Account, raw.Region),
		Repository: repository,
		Tag:        tag,
		Digest:     digest,
		OccurredAt: occurredAt,
	}, nil
}

// isArrival reports whether the action puts a new image into the registry the
// event was emitted for. A cross-region replication lands the image in the
// destination registry just as a push does, and ECR emits that event in the
// destination region, so the host built from the event names the registry a
// cluster in that region pulls from.
func isArrival(action string) bool {
	return strings.EqualFold(action, actionPush) || strings.EqualFold(action, actionReplicate)
}

// Host names the ECR registry of an account in a region.
func Host(account, region string) string {
	return fmt.Sprintf(hostFormat, account, region)
}
