package tarstream

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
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

// WriteDockerTar streams a standard `docker load` / `podman load` compatible tar archive to w
// without creating an intermediate tar file on disk.
func WriteDockerTar(w io.Writer, repoTag, configDigest string, configBytes []byte, layers []LayerFile) error {
	tw := tar.NewWriter(w)
	now := time.Now()

	configHex := strings.TrimPrefix(configDigest, "sha256:")
	configName := configHex + ".json"

	// 1. Write image config JSON
	if err := writeBytesEntry(tw, configName, configBytes, now); err != nil {
		return fmt.Errorf("write config entry: %w", err)
	}

	// 2. Stream each layer blob directly from disk
	layerNames := make([]string, 0, len(layers))
	seen := make(map[string]bool)
	for _, l := range layers {
		layerHex := strings.TrimPrefix(l.Digest, "sha256:")
		entryName := layerHex + ".tar"
		layerNames = append(layerNames, entryName)

		// Deduplicate identical empty/shared layers in tar archive while preserving order in manifest.json
		if seen[entryName] {
			continue
		}
		seen[entryName] = true

		if err := writeFileEntry(tw, entryName, l.Path, now); err != nil {
			return fmt.Errorf("write layer %s: %w", entryName, err)
		}
	}

	// 3. Write manifest.json
	var repoTags []string
	if repoTag != "" {
		repoTags = []string{repoTag}
	}
	manifest := []dockerManifestEntry{
		{
			Config:   configName,
			RepoTags: repoTags,
			Layers:   layerNames,
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := writeBytesEntry(tw, "manifest.json", manifestBytes, now); err != nil {
		return fmt.Errorf("write manifest.json: %w", err)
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
	defer f.Close()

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
