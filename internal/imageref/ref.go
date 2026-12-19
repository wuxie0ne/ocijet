package imageref

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"ocijet/internal/digest"
)

// Ref represents a normalized OCI/Docker image reference.
type Ref struct {
	Raw        string // original user input
	Registry   string // e.g., "docker.io", "ghcr.io"
	Repository string // e.g., "library/nginx", "owner/app"
	Tag        string // e.g., "latest", "1.27-alpine" (empty if digest-only)
	Digest     string // e.g., "sha256:..." (optional)
}

var (
	repoPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+|/)[a-z0-9]+)*$`)
	tagPattern  = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)
)

// ValidRegistry accepts only a hostname or IP, optionally with a port.
func ValidRegistry(first string) bool {
	u, err := url.Parse("https://" + first)
	return err == nil && u.Hostname() != "" && u.Host == first && u.User == nil && !strings.HasSuffix(first, ":")
}

// Parse normalizes an OCI/Docker image reference string.
func Parse(input string) (Ref, error) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return Ref{}, fmt.Errorf("empty image reference")
	}

	work := raw
	var dg string
	if idx := strings.Index(work, "@"); idx != -1 {
		dg = work[idx+1:]
		work = work[:idx]
		if _, err := digest.Hex(dg); err != nil {
			return Ref{}, err
		}
	}

	// Split registry if first path component contains '.' or ':' or is "localhost".
	registry := "docker.io"
	rest := work
	if slash := strings.Index(work, "/"); slash != -1 {
		first := work[:slash]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			if !ValidRegistry(first) {
				return Ref{}, fmt.Errorf("invalid registry name")
			}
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
		if !tagPattern.MatchString(tag) {
			return Ref{}, fmt.Errorf("invalid tag in %q", raw)
		}
	}

	repo := rest
	if !repoPattern.MatchString(repo) {
		return Ref{}, fmt.Errorf("invalid repository in %q", raw)
	}

	// Docker Hub official images live under "library/".
	if registry == "docker.io" && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}

	if tag == "" && dg == "" {
		tag = "latest"
	}

	return Ref{
		Raw:        raw,
		Registry:   registry,
		Repository: repo,
		Tag:        tag,
		Digest:     dg,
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
