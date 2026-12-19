package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ocijet/internal/config"
	"ocijet/internal/digest"
	"ocijet/internal/imageref"
)

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := NewClient(config.MirrorConfig{Name: srv.URL, URL: srv.URL}, nil)
	t.Cleanup(c.Close)
	return c
}

func metadata(t *testing.T, cfg []byte) []byte {
	t.Helper()
	m := ImageManifest{SchemaVersion: 2, MediaType: MediaTypeOCIImageManifest, Config: Descriptor{Digest: digest.Sum(cfg), Size: int64(len(cfg))}, Layers: []Descriptor{}}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestResolveVerifiesEveryObject(t *testing.T) {
	for _, tc := range []struct{ bad, want string }{
		{"", ""}, {"index", "sha256 mismatch"}, {"manifest", "sha256 mismatch"}, {"config", "sha256 mismatch"},
		{"size", "size mismatch"}, {"platform", "does not match"}, {"variant", "no manifest found"}, {"conflict", "conflicts"},
	} {
		t.Run("bad_"+tc.bad, func(t *testing.T) {
			target := Platform{OS: "linux", Architecture: "arm", Variant: "v7"}
			cfg := []byte(`{"os":"linux","architecture":"arm"}`)
			if tc.bad == "platform" {
				cfg = []byte(`{"os":"linux","architecture":"amd64"}`)
			}
			if tc.bad == "conflict" {
				cfg = []byte(`{"os":"linux","architecture":"arm","variant":"v6"}`)
			}
			m := metadata(t, cfg)
			selected := target
			if tc.bad == "variant" {
				selected.Variant = "v6"
			}
			desc := Descriptor{Platform: &selected, Digest: digest.Sum(m), Size: int64(len(m))}
			if tc.bad == "size" {
				desc.Size++
			}
			index, _ := json.Marshal(ManifestList{SchemaVersion: 2, MediaType: MediaTypeOCIImageIndex, Manifests: []Descriptor{desc}})
			ref := imageref.Ref{Registry: "example.org", Repository: "test", Digest: digest.Sum(index)}
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v2/test/manifests/" + ref.Digest:
					if tc.bad == "index" {
						_, _ = w.Write([]byte(" "))
					}
					_, _ = w.Write(index)
				case "/v2/test/manifests/" + desc.Digest:
					if tc.bad == "manifest" {
						_, _ = w.Write([]byte(" "))
					}
					_, _ = w.Write(m)
				case "/v2/test/blobs/" + digest.Sum(cfg):
					if tc.bad == "config" {
						_, _ = w.Write([]byte(strings.Replace(string(cfg), "arm", "x86", 1)))
						return
					}
					_, _ = w.Write(cfg)
				default:
					http.NotFound(w, r)
				}
			})
			img, err := Resolve(t.Context(), []*Client{c}, ref, target, nil, nil)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("want %q, got %v", tc.want, err)
				}
			} else if err != nil || img.Platform != target || img.Manifest.Digest != desc.Digest {
				t.Fatalf("img=%+v err=%v", img, err)
			}
		})
	}
}

func TestResolveCancelsSlowCompetitorAndReplacesFailure(t *testing.T) {
	started := make(chan struct{})
	slow := testClient(t, func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() })
	bad := testClient(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 404) })
	cfg := []byte(`{"os":"linux","architecture":"amd64"}`)
	m := metadata(t, cfg)
	good := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		case <-r.Context().Done():
			return
		}
		if strings.Contains(r.URL.Path, "manifests") {
			_, _ = w.Write(m)
		} else {
			_, _ = w.Write(cfg)
		}
	})
	ref, _ := imageref.Parse("nginx")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	store := NewHealthStore(t.TempDir())
	image, err := Resolve(ctx, []*Client{slow, bad, bad, good}, ref, Platform{OS: "linux", Architecture: "amd64"}, store, nil)
	if err != nil || image.Source != good {
		t.Fatalf("race: %v %v", image, err)
	}
	store.Save()
	store = NewHealthStore(filepath.Dir(store.path))
	sorted := store.SortMirrors([]config.MirrorConfig{bad.Mirror, slow.Mirror, good.Mirror})
	if sorted[0].URL != good.Mirror.URL || sorted[1].URL != slow.Mirror.URL {
		t.Fatalf("unhealthy order: %v", sorted)
	}
}

func TestRateLimit(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Retry-After", "17"); w.WriteHeader(429) })
	_, err := c.OpenBlobDirect(t.Context(), "demo", "blob")
	var rl *RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 17*time.Second {
		t.Fatalf("got %v", err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDockerAuthScopeAndRedirects(t *testing.T) {
	host := "registry.example.org"
	value := base64.StdEncoding.EncodeToString([]byte("user:example-token"))
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"auths":{"%s":{"auth":"%s"}}}`, host, value)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, m := range []config.MirrorConfig{{URL: "https://mirror.example.org"}, {URL: "http://" + host}} {
		if err := NewClient(m, nil).LoadDockerAuth(host, path); err == nil {
			t.Fatal("accepted non-origin auth")
		}
	}
	for _, mode := range []string{"basic", "bearer", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			c := NewClient(config.DirectMirror(host), nil)
			if err := c.LoadDockerAuth(host, path); err != nil {
				t.Fatal(err)
			}
			var tokens atomic.Int32
			tr := roundTrip(func(r *http.Request) (*http.Response, error) {
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}
				auth := r.Header.Get("Authorization")
				switch {
				case r.URL.Host == "cdn."+host:
					if auth != "" {
						t.Error("forwarded auth to CDN")
					}
				case r.URL.Host != host:
					t.Error("attempted a request to an unrelated auth service")
				case r.URL.Path == "/token":
					tokens.Add(1)
					if auth != "Basic "+value || r.URL.Query().Get("scope") != "repository:demo:pull" {
						t.Error("wrong token parameters")
					}
					resp.Body = io.NopCloser(strings.NewReader(`{"access_token":"local-token","expires_in":300}`))
				case auth == "":
					resp.StatusCode = 401
					challenge := `Basic realm="private"`
					if mode != "basic" {
						realm := host
						if mode == "foreign" {
							realm = "example.invalid"
						}
						challenge = fmt.Sprintf(`Bearer realm="https://%s/token",service="registry",scope="repository:demo:pull,push"`, realm)
					}
					resp.Header.Set("WWW-Authenticate", challenge)
				default:
					if (mode == "basic" && auth != "Basic "+value) || (mode == "bearer" && auth != "Bearer local-token") {
						t.Error("wrong registry auth")
					}
					resp.StatusCode = 307
					resp.Header.Set("Location", "https://cdn."+host+"/data")
				}
				return resp, nil
			})
			c.httpClient.Transport = tr
			c.noRedirClient.Transport = tr
			for range 2 {
				resp, err := c.OpenBlobDirect(t.Context(), "demo", "layer")
				if mode == "foreign" {
					if err == nil || !strings.Contains(err.Error(), "refusing") {
						t.Fatalf("got %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
			}
			if mode == "bearer" && tokens.Load() != 1 {
				t.Fatalf("fetched %d tokens", tokens.Load())
			}
		})
	}
}

func TestConfigFromAnotherMirror(t *testing.T) {
	cfg := []byte(`{"os":"linux","architecture":"amd64"}`)
	m := metadata(t, cfg)
	one := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "manifests") {
			_, _ = w.Write(m)
		} else {
			http.NotFound(w, r)
		}
	})
	two := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, digest.Sum(cfg)) {
			_, _ = w.Write(cfg)
		} else {
			http.NotFound(w, r)
		}
	})
	ref, _ := imageref.Parse("demo")
	img, err := Resolve(t.Context(), []*Client{one, two}, ref, Platform{OS: "linux", Architecture: "amd64"}, nil, nil)
	if err != nil || img.Source != one || string(img.Config) != string(cfg) {
		t.Fatalf("cross-source config: %v %v", img, err)
	}
}

func TestRedirectCacheAndSignedURLErrors(t *testing.T) {
	var registryRequests atomic.Int32
	cdn := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-2" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected CDN headers")
		}
		w.Header().Set("Content-Range", "bytes 0-2/3")
		w.WriteHeader(206)
		_, _ = w.Write([]byte("abc"))
	})
	src := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		registryRequests.Add(1)
		http.Redirect(w, r, cdn.Mirror.URL+"/blob?signature=example-secret", http.StatusTemporaryRedirect)
	})
	for range 2 {
		resp, err := src.OpenBlobRange(t.Context(), "demo", "layer", 0, 2)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if registryRequests.Load() != 1 {
		t.Fatal("redirect not reused")
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://cdn.example.org/blob?signature=example-secret", nil)
	hc := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("network unavailable") })}
	if _, err := doHTTP(hc, req); err == nil || strings.Contains(err.Error(), "example-secret") {
		t.Fatalf("unexpected error %v", err)
	}
}
