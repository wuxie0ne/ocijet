package registry

import (
	"fmt"
	"strings"
)

const (
	MediaTypeOCIImageIndex      = "application/vnd.oci.image.index.v1+json"
	MediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeOCIImageManifest   = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeDockerManifestV2   = "application/vnd.docker.distribution.manifest.v2+json"
)

// AcceptManifestHeader asks registries for OCI Index, Docker Manifest List, OCI Manifest, or Docker V2 Manifest.
var AcceptManifestHeader = strings.Join([]string{
	MediaTypeOCIImageIndex,
	MediaTypeDockerManifestList,
	MediaTypeOCIImageManifest,
	MediaTypeDockerManifestV2,
}, ", ")

// Platform describes an OCI target platform.
type Platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant,omitempty"`
}

// Descriptor describes a content-addressed OCI object.
type Descriptor struct {
	Annotations map[string]string `json:"annotations,omitempty"`
	MediaType   string            `json:"mediaType"`
	Size        int64             `json:"size"`
	Digest      string            `json:"digest"`
	Platform    *Platform         `json:"platform,omitempty"`
}

// ManifestList / OCI Image Index.
type ManifestList struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []Descriptor `json:"manifests"`
}

// ImageManifest represents a single-platform OCI / Docker V2 image manifest.
type ImageManifest struct {
	Raw           []byte       `json:"-"`
	Digest        string       `json:"-"`
	Selected      *Platform    `json:"-"`
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        Descriptor   `json:"config"`
	Layers        []Descriptor `json:"layers"`
}

// SelectPlatform chooses the best matching descriptor from a multi-arch manifest list.
func SelectPlatform(list ManifestList, targetOS, targetArch, targetVariant string) (*Descriptor, error) {
	targetOS = strings.ToLower(strings.TrimSpace(targetOS))
	targetArch = strings.ToLower(strings.TrimSpace(targetArch))
	targetVariant = strings.ToLower(strings.TrimSpace(targetVariant))

	var fallback *Descriptor
	for i := range list.Manifests {
		d := &list.Manifests[i]
		if d.Platform == nil {
			continue
		}
		// Skip attestation / unknown manifests
		if strings.EqualFold(d.Platform.OS, "unknown") || strings.EqualFold(d.Platform.Architecture, "unknown") {
			continue
		}
		if !strings.EqualFold(d.Platform.OS, targetOS) || !strings.EqualFold(d.Platform.Architecture, targetArch) {
			continue
		}
		v := strings.ToLower(d.Platform.Variant)
		if targetVariant != "" {
			if variantMatches(*d.Platform, targetVariant) {
				return d, nil
			}
			continue
		}
		// For arm64 without explicit variant, prefer "" or "v8"
		if targetArch == "arm64" && (v == "" || v == "v8") {
			return d, nil
		}
		if v == "" {
			return d, nil
		}
		if fallback == nil {
			fallback = d
		}
	}

	if fallback != nil {
		return fallback, nil
	}
	return nil, fmt.Errorf("no manifest found for platform %s", Platform{OS: targetOS, Architecture: targetArch, Variant: targetVariant})
}
