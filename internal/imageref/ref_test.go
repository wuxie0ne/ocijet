package imageref

import "testing"

func TestParse(t *testing.T) {
	cases := []struct {
		in      string
		reg     string
		repo    string
		tag     string
		digest  string
		repoTag string
	}{
		{"nginx", "docker.io", "library/nginx", "latest", "", "nginx:latest"},
		{"nginx:1.27-alpine", "docker.io", "library/nginx", "1.27-alpine", "", "nginx:1.27-alpine"},
		{"jellyfin/jellyfin:latest", "docker.io", "jellyfin/jellyfin", "latest", "", "jellyfin/jellyfin:latest"},
		{"index.docker.io/library/alpine:3.20", "docker.io", "library/alpine", "3.20", "", "alpine:3.20"},
		{"ghcr.io/owner/app:v1.2", "ghcr.io", "owner/app", "v1.2", "", "ghcr.io/owner/app:v1.2"},
		{"registry.k8s.io/pause:3.9", "registry.k8s.io", "pause", "3.9", "", "registry.k8s.io/pause:3.9"},
		{"localhost:5000/my/app:dev", "localhost:5000", "my/app", "dev", "", "localhost:5000/my/app:dev"},
		{"alpine@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "docker.io", "library/alpine", "", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", ""},
	}

	for _, tc := range cases {
		got, err := Parse(tc.in)
		if err != nil {
			t.Fatalf("Parse(%q) unexpected error: %v", tc.in, err)
		}
		if got.Registry != tc.reg || got.Repository != tc.repo || got.Tag != tc.tag || got.Digest != tc.digest {
			t.Fatalf("Parse(%q) = %+v, want reg=%q repo=%q tag=%q digest=%q",
				tc.in, got, tc.reg, tc.repo, tc.tag, tc.digest)
		}
		if got.RepoTag() != tc.repoTag {
			t.Fatalf("Parse(%q).RepoTag() = %q, want %q", tc.in, got.RepoTag(), tc.repoTag)
		}
	}
}

func TestRejectMalformedReference(t *testing.T) {
	for _, input := range []string{"", "nginx@sha256:abcd", "nginx@sha256:zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", "https://example.org/a", "nginx:", "demo/../admin", "a#b", "a%2fb", "repo/", "repo:'bad'"} {
		if _, err := Parse(input); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}
