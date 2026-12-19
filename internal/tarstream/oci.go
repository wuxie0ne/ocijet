package tarstream

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"ocijet/internal/digest"
	"ocijet/internal/registry"
)

func ociManifest(m *registry.ImageManifest) ([]byte, error) {
	// Preserve the original bytes, annotations and digest of native OCI images.
	if m.MediaType == registry.MediaTypeOCIImageManifest && len(m.Raw) > 0 {
		return m.Raw, nil
	}
	converted := *m
	converted.MediaType = registry.MediaTypeOCIImageManifest
	converted.Config.MediaType = "application/vnd.oci.image.config.v1+json"
	converted.Layers = make([]registry.Descriptor, len(m.Layers))
	copy(converted.Layers, m.Layers)
	for i, l := range converted.Layers {
		switch l.MediaType {
		case "application/vnd.docker.image.rootfs.diff.tar.gzip":
			converted.Layers[i].MediaType = "application/vnd.oci.image.layer.v1.tar+gzip"
		case "application/vnd.docker.image.rootfs.diff.tar":
			converted.Layers[i].MediaType = "application/vnd.oci.image.layer.v1.tar"
		default:
			if !strings.HasPrefix(l.MediaType, "application/vnd.oci.image.layer.") {
				return nil, fmt.Errorf("cannot convert layer type %q to OCI", l.MediaType)
			}
		}
	}
	return json.Marshal(converted)
}

func WriteOCIArchive(w io.Writer, images []Image) error {
	tw := tar.NewWriter(w)
	now := time.Now()
	if err := writeBytesEntry(tw, "oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`), now); err != nil {
		return err
	}
	seen := make(map[string]bool)
	index := registry.ManifestList{SchemaVersion: 2, MediaType: registry.MediaTypeOCIImageIndex}
	name := func(d string) string { return "blobs/sha256/" + strings.TrimPrefix(d, "sha256:") }
	for _, img := range images {
		raw, err := ociManifest(img.Manifest)
		if err != nil {
			return err
		}
		desc := registry.Descriptor{MediaType: registry.MediaTypeOCIImageManifest, Digest: digest.Sum(raw), Size: int64(len(raw)), Platform: &img.Platform}
		if img.RepoTag != "" {
			desc.Annotations = map[string]string{"org.opencontainers.image.ref.name": img.RepoTag, "io.containerd.image.name": img.RepoTag}
		}
		index.Manifests = append(index.Manifests, desc)
		if !seen[desc.Digest] {
			if err := writeBytesEntry(tw, name(desc.Digest), raw, now); err != nil {
				return err
			}
			seen[desc.Digest] = true
		}
		cfg := img.Manifest.Config.Digest
		if !seen[cfg] {
			if err := writeBytesEntry(tw, name(cfg), img.Config, now); err != nil {
				return err
			}
			seen[cfg] = true
		}
		for _, l := range img.Layers {
			if !seen[l.Digest] {
				if err := writeFileEntry(tw, name(l.Digest), l.Path, now); err != nil {
					return err
				}
				seen[l.Digest] = true
			}
		}
	}
	raw, err := json.Marshal(index)
	if err != nil {
		return err
	}
	if err := writeBytesEntry(tw, "index.json", raw, now); err != nil {
		return err
	}
	return tw.Close()
}
