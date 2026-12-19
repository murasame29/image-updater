// Package ghcr adapts the GitHub Container Registry to the registry ports.
//
// Everything GHCR specific lives here: the registry_package webhook payload and
// the token exchange of ghcr.io. Reading the image metadata is plain OCI
// distribution API, which the oci package serves for every registry.
package ghcr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/murasame29/image-updater/internal/model"
)

// Kind is the registry kind GHCR events and images are tagged with.
const Kind = model.RegistryGHCR

// Host is the only registry host GHCR serves.
const Host = "ghcr.io"

const (
	actionPublished = "published"
	actionUpdated   = "updated"
	packageTypeOCI  = "container"
)

// packageEvent is the registry_package webhook payload. Only the fields that
// name the pushed image are read.
type packageEvent struct {
	Action          string `json:"action"`
	RegistryPackage *struct {
		Name           string `json:"name"`
		Namespace      string `json:"namespace"`
		PackageType    string `json:"package_type"`
		PackageVersion struct {
			Version           string `json:"version"`
			PackageURL        string `json:"package_url"`
			UpdatedAt         string `json:"updated_at"`
			ContainerMetadata struct {
				Tag struct {
					Name   string `json:"name"`
					Digest string `json:"digest"`
				} `json:"tag"`
			} `json:"container_metadata"`
		} `json:"package_version"`
	} `json:"registry_package"`
}

// Decoder turns a registry_package webhook payload into a domain event.
type Decoder struct{}

var _ model.EventDecoder = Decoder{}

// Decode parses a registry_package payload.
//
// Returns:
//
//	The event, ErrPayloadNotRecognized when the payload is not a
//	registry_package event, ErrEventIgnored when it is one that is not a tagged
//	container push, or an error when it cannot be read at all.
func (Decoder) Decode(payload []byte) (model.ImagePushEvent, error) {
	var raw packageEvent
	if err := json.NewDecoder(bytes.NewReader(payload)).Decode(&raw); err != nil {
		return model.ImagePushEvent{}, fmt.Errorf("failed to unmarshal the GHCR event: %w", err)
	}

	if raw.RegistryPackage == nil {
		return model.ImagePushEvent{}, fmt.Errorf("%w: no registry_package field", model.ErrPayloadNotRecognized)
	}

	pkg := raw.RegistryPackage
	if raw.Action != "" && raw.Action != actionPublished && raw.Action != actionUpdated {
		return model.ImagePushEvent{}, fmt.Errorf("%w: action is %q", model.ErrEventIgnored, raw.Action)
	}

	if !strings.EqualFold(pkg.PackageType, packageTypeOCI) {
		return model.ImagePushEvent{}, fmt.Errorf("%w: package type is %q", model.ErrEventIgnored, pkg.PackageType)
	}

	repository, urlTag := splitPackageURL(pkg.PackageVersion.PackageURL)
	if repository == "" && pkg.Namespace != "" && pkg.Name != "" {
		repository = pkg.Namespace + "/" + pkg.Name
	}

	tag := strings.TrimSpace(pkg.PackageVersion.ContainerMetadata.Tag.Name)
	if tag == "" {
		tag = urlTag
	}

	// An untagged manifest (a platform manifest of an index, an attestation) has
	// nothing a deployment can reference.
	if repository == "" || tag == "" {
		return model.ImagePushEvent{}, fmt.Errorf("%w: the event carries no repository or tag", model.ErrEventIgnored)
	}

	digest := pkg.PackageVersion.ContainerMetadata.Tag.Digest
	if digest == "" && strings.HasPrefix(pkg.PackageVersion.Version, "sha256:") {
		digest = pkg.PackageVersion.Version
	}

	// The timestamp is only used for logging, so a malformed one is not worth
	// dropping the event over.
	occurredAt, _ := time.Parse(time.RFC3339, pkg.PackageVersion.UpdatedAt)

	return model.ImagePushEvent{
		Kind: Kind,
		Host: Host,
		// GHCR serves lower case repository names only.
		Repository: strings.ToLower(repository),
		Tag:        tag,
		Digest:     digest,
		OccurredAt: occurredAt,
	}, nil
}

// splitPackageURL splits "ghcr.io/owner/name:tag" into the repository and the
// tag. Either is empty when the URL does not carry it.
func splitPackageURL(url string) (repository, tag string) {
	url = strings.TrimSpace(url)
	url = strings.TrimPrefix(url, Host+"/")
	if url == "" || strings.Contains(url, "@") {
		return strings.SplitN(url, "@", 2)[0], ""
	}

	if i := strings.LastIndex(url, ":"); i > strings.LastIndex(url, "/") {
		return url[:i], url[i+1:]
	}

	return url, ""
}
