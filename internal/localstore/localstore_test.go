package localstore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

func TestExtractLayersFromTarStreamLegacyAndGzip(t *testing.T) {
	rawLayer1 := []byte("uncompressed-layer-1-content-for-reuse")
	sum1 := sha256.Sum256(rawLayer1)
	diffID1 := "sha256:" + hex.EncodeToString(sum1[:])
	digest1 := "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	rawLayer2 := []byte("uncompressed-layer-2-content-will-be-gzipped")
	sum2 := sha256.Sum256(rawLayer2)
	diffID2 := "sha256:" + hex.EncodeToString(sum2[:])
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(rawLayer2)
	_ = gw.Close()
	gzSum2 := sha256.Sum256(gzBuf.Bytes())
	digest2 := "sha256:" + hex.EncodeToString(gzSum2[:])

	// Build a synthetic `docker save` tar containing both legacy layer.tar and OCI blobs/sha256/*
	var saveTar bytes.Buffer
	tw := tar.NewWriter(&saveTar)
	entries := []struct {
		name string
		data []byte
	}{
		{"manifest.json", []byte(`[]`)},
		{"deadbeef/layer.tar", rawLayer1},
		{"blobs/sha256/" + hex.EncodeToString(gzSum2[:]), gzBuf.Bytes()},
	}
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()

	outDir := t.TempDir()
	wanted := []WantedLayer{
		{Digest: digest1, DiffID: diffID1},
		{Digest: digest2, DiffID: diffID2},
	}

	got, err := ExtractLayersFromTarStream(&saveTar, wanted, outDir)
	if err != nil {
		t.Fatalf("ExtractLayersFromTarStream failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("extracted %d layers, want 2", len(got))
	}

	b1, err := os.ReadFile(got[digest1])
	if err != nil || !bytes.Equal(b1, rawLayer1) {
		t.Fatalf("layer1 content mismatch: err=%v", err)
	}
	b2, err := os.ReadFile(got[digest2])
	if err != nil || !bytes.Equal(b2, gzBuf.Bytes()) {
		t.Fatalf("layer2 content mismatch: err=%v", err)
	}
}

func TestRejectMislabelledLocalBlob(t *testing.T) {
	expected := "sha256:" + strings.Repeat("1", 64)
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	if err := w.WriteHeader(&tar.Header{Name: "blobs/sha256/" + expected[7:], Size: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := ExtractLayersFromTarStream(&buf, []WantedLayer{{Digest: expected, DiffID: expected}}, t.TempDir())
	if err != nil || len(got) != 0 {
		t.Fatalf("invalid local layer accepted: %v %v", got, err)
	}
}
