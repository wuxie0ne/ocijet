package tarstream

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteDockerTar(t *testing.T) {
	dir := t.TempDir()
	layerPath := filepath.Join(dir, "layer0")
	layerPayload := []byte("fake-layer-gzip-bytes")
	if err := os.WriteFile(layerPath, layerPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	cfgBytes := []byte(`{"architecture":"arm64","os":"linux"}`)
	var out bytes.Buffer
	err := WriteDockerTar(&out, "alpine:3.20", "sha256:aaaa1111", cfgBytes, []LayerFile{
		{Digest: "sha256:bbbb2222", Path: layerPath},
	})
	if err != nil {
		t.Fatalf("WriteDockerTar failed: %v", err)
	}

	tr := tar.NewReader(&out)
	entries := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read error: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries[hdr.Name] = data
	}

	if !bytes.Equal(entries["aaaa1111.json"], cfgBytes) {
		t.Fatalf("config entry mismatch")
	}
	if !bytes.Equal(entries["bbbb2222.tar"], layerPayload) {
		t.Fatalf("layer entry mismatch")
	}

	var manifest []dockerManifestEntry
	if err := json.Unmarshal(entries["manifest.json"], &manifest); err != nil {
		t.Fatalf("invalid manifest.json: %v", err)
	}
	if len(manifest) != 1 || manifest[0].Config != "aaaa1111.json" || len(manifest[0].RepoTags) != 1 || manifest[0].RepoTags[0] != "alpine:3.20" {
		t.Fatalf("unexpected manifest content: %+v", manifest)
	}
}
