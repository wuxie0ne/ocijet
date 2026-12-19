package tarstream

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"ocijet/internal/digest"
	"ocijet/internal/registry"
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
	err := WriteDockerTar(&out, []Image{{RepoTag: "alpine:3.20", Manifest: &registry.ImageManifest{Config: registry.Descriptor{Digest: "sha256:aaaa1111"}}, Config: cfgBytes, Layers: []LayerFile{{Digest: "sha256:bbbb2222", Path: layerPath}}}})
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

func TestConvertDockerToOCI(t *testing.T) {
	cfg := []byte(`{"os":"linux","architecture":"amd64"}`)
	blob := []byte("layer")
	file := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(file, blob, 0600); err != nil {
		t.Fatal(err)
	}
	m := &registry.ImageManifest{MediaType: registry.MediaTypeDockerManifestV2, SchemaVersion: 2,
		Config: registry.Descriptor{MediaType: "application/vnd.docker.container.image.v1+json", Size: int64(len(cfg)), Digest: digest.Sum(cfg)},
		Layers: []registry.Descriptor{{Digest: digest.Sum(blob), Size: int64(len(blob)), MediaType: "application/vnd.docker.image.rootfs.diff.tar.gzip"}}}
	image := Image{Manifest: m, RepoTag: "example.org/app:v1", Config: cfg, Layers: []LayerFile{{Digest: m.Layers[0].Digest, Path: file}}}
	var out bytes.Buffer
	if err := WriteOCIArchive(&out, []Image{image, image}); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	entries := make(map[string][]byte)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := entries[header.Name]; exists {
			t.Fatal("duplicate blob")
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries[header.Name] = b
	}
	if len(entries) != 5 {
		t.Fatal("wrong OCI layout")
	}
	var index registry.ManifestList
	if err := json.Unmarshal(entries["index.json"], &index); err != nil || len(index.Manifests) != 2 {
		t.Fatal("invalid OCI index")
	}
	d := index.Manifests[0]
	raw := entries["blobs/sha256/"+d.Digest[7:]]
	if digest.Sum(raw) != d.Digest || int64(len(raw)) != d.Size {
		t.Fatal("incorrect OCI descriptor")
	}
	var converted registry.ImageManifest
	if err := json.Unmarshal(raw, &converted); err != nil {
		t.Fatal(err)
	}
	if converted.MediaType != registry.MediaTypeOCIImageManifest || converted.Config.MediaType != "application/vnd.oci.image.config.v1+json" || converted.Layers[0].MediaType != "application/vnd.oci.image.layer.v1.tar+gzip" {
		t.Fatalf("wrong media types: %+v", converted)
	}
	if m.Layers[0].MediaType == converted.Layers[0].MediaType {
		t.Fatal("conversion mutated input")
	}
}
