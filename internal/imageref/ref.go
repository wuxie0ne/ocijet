package imageref

import (
	"fmt"
	"strings"
)

// Ref represents a normalized OCI/Docker image reference.
type Ref struct {
	Raw        string // original user input
	Registry   string // e.g., "docker.io", "ghcr.io"
	Repository string // e.g., "library/nginx", "owner/app"
	Tag        string // e.g., "latest", "1.27-alpine" (empty if digest-only)
	Digest     string // e.g., "sha256:..." (optional)
}

// Parse normalizes an OCI/Docker image reference string.
func Parse(input string) (Ref, error) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return Ref{}, fmt.Errorf("empty image reference")
	}

	work := raw
	var digest string
	if idx := strings.Index(work, "@"); idx != -1 {
		digest = work[idx+1:]
		work = work[:idx]
		if !strings.HasPrefix(digest, "sha256:") || len(digest) < 15 {
			return Ref{}, fmt.Errorf("invalid digest %q", digest)
		}
	}

	// Split registry if first path component contains '.' or ':' or is "localhost".
	registry := "docker.io"
	rest := work
	if slash := strings.Index(work, "/"); slash != -1 {
		first := work[:slash]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			registry = strings.ToLower(first)
			rest = work[slash+1:]
		}
	}

	// Normalize Docker Hub aliases.
	switch registry {
	case "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		registry = "docker.io"
	}

	// Extract tag (must be after last slash so port numbers aren't confused).
	var tag string
	lastSlash := strings.LastIndex(rest, "/")
	colon := strings.LastIndex(rest, ":")
	if colon > lastSlash {
		tag = rest[colon+1:]
		rest = rest[:colon]
		if tag == "" {
			return Ref{}, fmt.Errorf("empty tag in %q", raw)
		}
	}

	repo := strings.Trim(rest, "/")
	if repo == "" {
		return Ref{}, fmt.Errorf("empty repository in %q", raw)
	}

	// Docker Hub official images live under "library/".
	if registry == "docker.io" && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}

	if tag == "" && digest == "" {
		tag = "latest"
	}

	return Ref{
		Raw:        raw,
		Registry:   registry,
		Repository: repo,
		Tag:        tag,
		Digest:     digest,
	}, nil
}

// Reference returns the manifest reference (digest if set, otherwise tag).
func (r Ref) Reference() string {
	if r.Digest != "" {
		return r.Digest
	}
	return r.Tag
}

// RepoTag returns a clean Docker RepoTag string suitable for `docker load` manifest.json.
func (r Ref) RepoTag() string {
	tag := r.Tag
	if tag == "" {
		return ""
	}
	if r.Registry == "docker.io" {
		repo := strings.TrimPrefix(r.Repository, "library/")
		return repo + ":" + tag
	}
	return r.Registry + "/" + r.Repository + ":" + tag
}

// String returns the canonical full image reference.
func (r Ref) String() string {
	base := r.Registry + "/" + r.Repository
	if r.Tag != "" {
		base += ":" + r.Tag
	}
	if r.Digest != "" {
		base += "@" + r.Digest
	}
	return base
}
