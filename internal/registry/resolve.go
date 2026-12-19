package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"ocijet/internal/digest"
	"ocijet/internal/imageref"
)

// Image contains the verified metadata for a single platform.
type Image struct {
	Manifest *ImageManifest
	Config   []byte
	Platform Platform
	Source   *Client
}

func (m *ImageManifest) validate() error {
	if m.SchemaVersion != 2 || m.Layers == nil {
		return fmt.Errorf("expected a schema 2 image manifest with layers")
	}
	if m.Config.Size < 1 || m.Config.Size > 10<<20 {
		return fmt.Errorf("invalid config size %d", m.Config.Size)
	}
	if _, err := digest.Hex(m.Config.Digest); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	sizes := make(map[string]int64)
	var total int64
	for i, l := range m.Layers {
		if _, err := digest.Hex(l.Digest); err != nil {
			return fmt.Errorf("layer %d: %w", i+1, err)
		}
		if l.Size < 1 || l.Size > math.MaxInt64-total {
			return fmt.Errorf("invalid layer %d size %d", i+1, l.Size)
		}
		if prev, ok := sizes[l.Digest]; ok && prev != l.Size {
			return fmt.Errorf("conflicting sizes for %s", l.Digest)
		}
		sizes[l.Digest] = l.Size
		total += l.Size
	}
	return nil
}

func (p Platform) String() string {
	value := p.OS + "/" + p.Architecture
	if p.Variant != "" {
		value += "/" + p.Variant
	}
	return value
}

func (m *ImageManifest) checkPlatform(data []byte, target Platform) (Platform, error) {
	var actual Platform
	if err := json.Unmarshal(data, &actual); err != nil {
		return actual, fmt.Errorf("parse image config: %w", err)
	}
	if actual.OS != "linux" {
		return actual, fmt.Errorf("unsupported image OS %q: only Linux images are supported", actual.OS)
	}
	// The variant is optional in an image config. A verified index can supply it.
	if m.Selected != nil {
		if actual.Variant == "" {
			actual.Variant = m.Selected.Variant
		}
		if m.Selected.Variant != "" && !strings.EqualFold(actual.Variant, m.Selected.Variant) {
			return actual, fmt.Errorf("index variant %q conflicts with config %q", m.Selected.Variant, actual.Variant)
		}
	}
	if !strings.EqualFold(actual.Architecture, target.Architecture) || !variantMatches(actual, target.Variant) {
		return actual, fmt.Errorf("image platform %s does not match requested %s", actual, target)
	}
	return actual, nil
}

func variantMatches(p Platform, want string) bool {
	return want == "" || strings.EqualFold(p.Variant, want) || (p.Architecture == "arm64" && p.Variant == "" && want == "v8")
}

// Resolve races up to three mirrors. A fast response only wins once its config
// and target platform have also been checked. Cancelled competitors stay neutral.
func Resolve(ctx context.Context, clients []*Client, ref imageref.Ref, target Platform, health *HealthStore, logf func(string, ...any)) (*Image, error) {
	race, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		image *Image
		err   error
	}
	results := make(chan result, len(clients))
	start := func(c *Client) {
		go func() {
			before := time.Now()
			attempt, stop := context.WithTimeout(race, 45*time.Second)
			defer stop()
			img, err := c.resolve(attempt, ref, target)
			if race.Err() == nil {
				health.Record(c.Mirror.URL, err == nil, time.Since(before))
			}
			if err != nil {
				err = fmt.Errorf("%s: %w", c.Mirror.Name, err)
			}
			results <- result{img, err}
		}()
	}
	next := min(3, len(clients))
	for _, c := range clients[:next] {
		start(c)
	}
	var failures []error
	var winner, incomplete *Image
	for done := 0; done < next; done++ {
		r := <-results
		if winner != nil || ctx.Err() != nil {
			continue
		}
		if r.err == nil {
			winner = r.image
			cancel()
			continue
		}
		if incomplete == nil && r.image != nil {
			incomplete = r.image
		}
		failures = append(failures, r.err)
		if logf != nil {
			logf("[manifest] %v", r.err)
		}
		if next < len(clients) {
			start(clients[next])
			next++
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if winner != nil {
		return winner, nil
	}
	// Some mirrors cache manifests but not their blobs. Only after the
	// normal race fails, try the pinned config on the other blob endpoints.
	if incomplete != nil {
		for _, c := range clients {
			if c == incomplete.Source {
				continue
			}
			fallback, stop := context.WithTimeout(ctx, 20*time.Second)
			img, err := c.withConfig(fallback, ref.Repository, incomplete.Manifest, target)
			stop()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil {
				img.Source = incomplete.Source
				if logf != nil {
					logf("[config] recovered via %s", c.Mirror.Name)
				}
				return img, nil
			}
		}
	}
	if len(failures) == 0 {
		return nil, fmt.Errorf("no mirrors for %s", ref.Registry)
	}
	return nil, fmt.Errorf("could not resolve %s: %w", ref.String(), errors.Join(failures...))
}

func (c *Client) resolve(ctx context.Context, ref imageref.Ref, target Platform) (*Image, error) {
	m, err := c.FetchManifest(ctx, ref.Repository, ref.Reference(), target.OS, target.Architecture, target.Variant)
	if err != nil {
		return nil, err
	}
	return c.withConfig(ctx, ref.Repository, m, target)
}

func (c *Client) withConfig(ctx context.Context, repo string, m *ImageManifest, target Platform) (*Image, error) {
	b, err := c.FetchBlobBytes(ctx, repo, m.Config.Digest, m.Config.Size)
	if err != nil {
		return &Image{Manifest: m, Source: c}, fmt.Errorf("fetch config: %w", err)
	}
	if int64(len(b)) != m.Config.Size {
		return nil, fmt.Errorf("config size mismatch")
	}
	actual, err := m.checkPlatform(b, target)
	if err != nil {
		return nil, err
	}
	return &Image{Manifest: m, Config: b, Platform: actual, Source: c}, nil
}
