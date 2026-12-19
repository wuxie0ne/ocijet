package digest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidationAndCancellation(t *testing.T) {
	data := []byte("layer")
	dg := Sum(data)
	for _, invalid := range []string{"", "sha256:123", "sha512:" + dg[7:], "sha256:" + strings.Repeat(".", 64), strings.ToUpper(dg)} {
		if _, err := Hex(invalid); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
	if _, err := Hex(dg); err != nil {
		t.Fatal(err)
	}
	if err := Verify(data, dg); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(Verify(nil, dg), ErrMismatch) {
		t.Fatal("missing mismatch")
	}
	file := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyFile(t.Context(), file, dg); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(VerifyFile(t.Context(), file, Sum(nil)), ErrMismatch) {
		t.Fatal("accepted wrong file")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(VerifyFile(ctx, file, dg), context.Canceled) {
		t.Fatal("ignored cancellation")
	}
}
