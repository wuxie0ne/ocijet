package localstore

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"ocijet/internal/digest"
)

// ImageRef points to a local Docker/Podman image containing a needed layer.
type ImageRef struct {
	ImageID string
	Size    int64
}

// WantedLayer describes a target image layer we hope to reuse locally.
type WantedLayer struct {
	Digest string // compressed blob digest from manifest ("sha256:...")
	DiffID string // uncompressed diff_id from config rootfs.diff_ids ("sha256:...")
}

// ParseConfigDiffIDs extracts rootfs.diff_ids from an OCI/Docker image config JSON.
func ParseConfigDiffIDs(configBytes []byte) ([]string, error) {
	var cfg struct {
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(configBytes, &cfg); err != nil {
		return nil, err
	}
	return cfg.RootFS.DiffIDs, nil
}

// DetectRuntime finds an available container CLI ("docker" or "podman").
func DetectRuntime(preferred string) string {
	pref := strings.ToLower(strings.TrimSpace(preferred))
	switch pref {
	case "none", "off", "false":
		return ""
	case "docker", "podman":
		if p, err := exec.LookPath(pref); err == nil {
			return p
		}
		return ""
	default:
		for _, bin := range []string{"docker", "podman"} {
			if p, err := exec.LookPath(bin); err == nil {
				return p
			}
		}
		return ""
	}
}

// IndexLocalLayers inspects local images in Docker/Podman and maps each diff_id ("sha256:...")
// to the smallest local image that contains it.
func IndexLocalLayers(ctx context.Context, runtimeBin string) (map[string]ImageRef, error) {
	if runtimeBin == "" {
		return nil, nil
	}
	ictx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	listCmd := exec.CommandContext(ictx, runtimeBin, "images", "--no-trunc", "--quiet")
	out, err := listCmd.Output()
	if err != nil {
		return nil, err
	}

	seenID := make(map[string]bool)
	var ids []string
	for _, line := range strings.Split(string(out), "\n") {
		id := strings.TrimSpace(line)
		if id == "" || seenID[id] {
			continue
		}
		seenID[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	inspectArgs := append([]string{"image", "inspect"}, ids...)
	inspCmd := exec.CommandContext(ictx, runtimeBin, inspectArgs...)
	inspOut, err := inspCmd.Output()
	if err != nil {
		return nil, err
	}

	var images []struct {
		ID     string `json:"Id"`
		Size   int64  `json:"Size"`
		RootFS struct {
			Layers []string `json:"Layers"`
		} `json:"RootFS"`
	}
	if err := json.Unmarshal(inspOut, &images); err != nil {
		return nil, err
	}

	index := make(map[string]ImageRef)
	for _, img := range images {
		for _, diffID := range img.RootFS.Layers {
			d := strings.ToLower(strings.TrimSpace(diffID))
			if d == "" {
				continue
			}
			existing, ok := index[d]
			if !ok || (img.Size > 0 && (existing.Size == 0 || img.Size < existing.Size)) {
				index[d] = ImageRef{ImageID: img.ID, Size: img.Size}
			}
		}
	}
	return index, nil
}

// ExtractFromImage streams `docker/podman save <imageID>` and extracts only the requested layers
// into outDir, returning map[digest]localFilePath.
func ExtractFromImage(ctx context.Context, runtimeBin, imageID string, wanted []WantedLayer, outDir string) (map[string]string, error) {
	if len(wanted) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}

	// Use a cancelable child context so we can terminate `docker save` early once all wanted layers are extracted
	saveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(saveCtx, runtimeBin, "save", imageID)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	extracted, extractErr := ExtractLayersFromTarStream(stdout, wanted, outDir)
	cancel()
	_ = stdout.Close()
	_ = cmd.Wait()

	return extracted, extractErr
}

// ExtractLayersFromTarStream scans a Docker/OCI save tar stream in a single pass and extracts
// entries matching any wanted layer (by compressed Digest or uncompressed DiffID).
func ExtractLayersFromTarStream(r io.Reader, wanted []WantedLayer, outDir string) (map[string]string, error) {
	wantByDigest := make(map[string]WantedLayer, len(wanted))
	wantByDiffID := make(map[string]WantedLayer, len(wanted))
	for _, w := range wanted {
		if _, err := digest.Hex(w.Digest); err != nil {
			return nil, err
		}
		if w.DiffID != "" {
			if _, err := digest.Hex(w.DiffID); err != nil {
				return nil, err
			}
		}
		if w.Digest != "" {
			wantByDigest[strings.ToLower(w.Digest)] = w
		}
		if w.DiffID != "" {
			wantByDiffID[strings.ToLower(w.DiffID)] = w
		}
	}

	found := make(map[string]string, len(wanted))
	tr := tar.NewReader(r)

	for len(found) < len(wanted) {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return found, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size <= 0 {
			continue
		}

		name := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if name == "manifest.json" || name == "oci-layout" || name == "index.json" || name == "repositories" || strings.HasSuffix(name, ".json") {
			continue
		}

		// A matching OCI filename is a hint only. Verify the bytes as
		// they are copied and never reinterpret a consumed entry.
		if hexPart, ok := strings.CutPrefix(name, "blobs/sha256/"); ok {
			cand := "sha256:" + strings.ToLower(hexPart)
			wl, wanted := wantByDigest[cand]
			if !wanted {
				wl, wanted = wantByDiffID[cand]
			}
			if wanted {
				if _, already := found[wl.Digest]; !already {
					dst := filepath.Join(outDir, strings.TrimPrefix(wl.Digest, "sha256:")+".reuse")
					if err := writeReaderToFile(dst, tr, cand); err == nil {
						found[wl.Digest] = dst
					}
				}
				continue
			}
		}

		// Only inspect plausible layer files (`*.tar`, `*/layer.tar`, or `blobs/sha256/*`)
		isCandidate := strings.HasSuffix(name, ".tar") || strings.HasPrefix(name, "blobs/sha256/")
		if !isCandidate {
			continue
		}

		// Single-pass stream to temp file while computing uncompressed DiffID
		tmpPath := filepath.Join(outDir, fmt.Sprintf("probe-%d.tmp", time.Now().UnixNano()))
		diffID, err := copyAndComputeDiffID(tmpPath, tr)
		if err != nil {
			_ = os.Remove(tmpPath)
			continue
		}

		if wl, ok := wantByDiffID[diffID]; ok {
			if _, already := found[wl.Digest]; !already {
				dst := filepath.Join(outDir, fmt.Sprintf("%s.reuse", strings.TrimPrefix(wl.Digest, "sha256:")))
				if err := os.Rename(tmpPath, dst); err == nil {
					found[wl.Digest] = dst
					continue
				}
			}
		}
		_ = os.Remove(tmpPath)
	}

	return found, nil
}

func writeReaderToFile(dst string, r io.Reader, want string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, h), r)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != want {
		_ = os.Remove(dst)
		return fmt.Errorf("local layer digest mismatch")
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return closeErr
	}
	return nil
}

// copyAndComputeDiffID saves r to dst and returns the SHA256 ("sha256:<hex>") of its uncompressed content.
func copyAndComputeDiffID(dst string, r io.Reader) (id string, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	magic, err := br.Peek(2)
	if err != nil && err != io.EOF {
		return "", err
	}

	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := f.Close(); err == nil && closeErr != nil {
			err = closeErr
			id = ""
		}
	}()

	// Check gzip magic bytes (0x1f 0x8b)
	if len(magic) == 2 && bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		// Copy raw gzip to file first, then hash gunzipped stream
		if _, err := io.Copy(f, br); err != nil {
			return "", err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		gr, err := gzip.NewReader(f)
		if err != nil {
			return "", err
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, gr)
		_ = gr.Close()
		if copyErr != nil {
			return "", copyErr
		}
		return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
	}

	// Uncompressed tar: hash directly while writing to file
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), br); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
