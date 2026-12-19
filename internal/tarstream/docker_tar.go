package tarstream

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"ocijet/internal/registry"
)

// LayerFile represents a downloaded, verified OCI layer blob on disk.
type LayerFile struct {
	Digest string // "sha256:<hex>"
	Path   string // local file path
}

type dockerManifestEntry struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

// Image keeps the original layer order even when downloads finish out of order.
type Image struct {
	RepoTag  string
	Manifest *registry.ImageManifest
	Platform registry.Platform
	Config   []byte
	Layers   []LayerFile
}

// WriteDockerTar writes one manifest entry per image. Shared blobs are
// emitted once even when several tags or repositories reference them.
func WriteDockerTar(w io.Writer, images []Image) error {
	tw := tar.NewWriter(w)
	seen := make(map[string]bool)
	now := time.Now()
	var entries []dockerManifestEntry
	for _, img := range images {
		cfg := strings.TrimPrefix(img.Manifest.Config.Digest, "sha256:") + ".json"
		if !seen[cfg] {
			if err := writeBytesEntry(tw, cfg, img.Config, now); err != nil {
				return err
			}
			seen[cfg] = true
		}
		entry := dockerManifestEntry{Config: cfg, Layers: make([]string, 0, len(img.Layers))}
		if img.RepoTag != "" {
			entry.RepoTags = []string{img.RepoTag}
		}
		for _, l := range img.Layers {
			name := strings.TrimPrefix(l.Digest, "sha256:") + ".tar"
			entry.Layers = append(entry.Layers, name)
			if !seen[name] {
				if err := writeFileEntry(tw, name, l.Path, now); err != nil {
					return fmt.Errorf("write layer %s: %w", name, err)
				}
				seen[name] = true
			}
		}
		entries = append(entries, entry)
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	if err := writeBytesEntry(tw, "manifest.json", raw, now); err != nil {
		return err
	}
	return tw.Close()
}

func writeBytesEntry(tw *tar.Writer, name string, data []byte, modTime time.Time) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0o644,
		Size:    int64(len(data)),
		ModTime: modTime,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func writeFileEntry(tw *tar.Writer, name, path string, modTime time.Time) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return err
	}

	hdr := &tar.Header{
		Name:    name,
		Mode:    0o644,
		Size:    fi.Size(),
		ModTime: modTime,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}
