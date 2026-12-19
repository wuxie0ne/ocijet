//go:build linux && !android

package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"ocijet/internal/cfroute"
	"ocijet/internal/config"
	"ocijet/internal/imageref"
	"ocijet/internal/registry"
)

type session struct {
	*options
	ctx     context.Context
	cancel  context.CancelFunc
	health  *registry.HealthStore
	router  *cfroute.Router
	probe   sync.WaitGroup
	clients map[string][]*registry.Client
}

func newSession(parent context.Context, o *options) (*session, error) {
	if o.noCache {
		dir, err := os.MkdirTemp("", "ocijet-*")
		if err != nil {
			return nil, err
		}
		o.cfg.CacheDir = dir
	}
	s := &session{options: o, clients: make(map[string][]*registry.Client), health: registry.NewHealthStore(o.cfg.CacheDir)}
	if o.timeout > 0 {
		s.ctx, s.cancel = context.WithTimeout(parent, o.timeout)
	} else {
		s.ctx, s.cancel = context.WithCancel(parent)
	}
	return s, nil
}

func (s *session) close() {
	s.cancel()
	s.probe.Wait()
	for _, clients := range s.clients {
		for _, c := range clients {
			c.Close()
		}
	}
	if s.noCache {
		_ = os.RemoveAll(s.cfg.CacheDir)
	} else {
		s.health.Save()
	}
}

func (s *session) debug(format string, args ...any) {
	if s.verbose {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}

func (s *session) forRegistry(host string) ([]*registry.Client, error) {
	if clients, ok := s.clients[host]; ok {
		return clients, nil
	}
	mirrors := s.cfg.MirrorsForRegistry(host)
	if s.auth != "" {
		mirrors = []config.MirrorConfig{config.DirectMirror(host)}
	} else if len(s.overrides) > 0 {
		mirrors = s.overrides
	}
	if len(mirrors) == 0 {
		return nil, fmt.Errorf("no enabled mirrors for %s", host)
	}
	if s.cfg.CFRoute.Enabled && s.router == nil {
		for _, m := range mirrors {
			if m.CFBacked || m.URL == "https://registry-1.docker.io" {
				s.router = cfroute.NewRouter(s.cfg.CFRoute, s.cfg.CacheDir, nil)
				s.probe.Add(1)
				go func() { defer s.probe.Done(); _ = s.router.EnsureReady(s.ctx, "", "") }()
				break
			}
		}
	}
	var clients []*registry.Client
	for _, m := range s.health.SortMirrors(mirrors) {
		c := registry.NewClient(m, s.router)
		if s.auth != "" {
			if err := c.LoadDockerAuth(host, s.authFile); err != nil {
				return nil, err
			}
		}
		clients = append(clients, c)
	}
	s.clients[host] = clients
	return clients, nil
}

func (s *session) resolve(ref imageref.Ref) (*registry.Image, []*registry.Client, error) {
	clients, err := s.forRegistry(ref.Registry)
	if err != nil {
		return nil, nil, err
	}
	start := time.Now()
	img, err := registry.Resolve(s.ctx, clients, ref, s.target, s.health, s.debug)
	if err != nil {
		return nil, nil, err
	}
	s.debug("[manifest] %s from %s in %s", img.Manifest.Digest, img.Source.Mirror.Name, time.Since(start).Round(time.Millisecond))
	ordered := []*registry.Client{img.Source}
	for _, c := range clients {
		if c != img.Source {
			ordered = append(ordered, c)
		}
	}
	return img, ordered, nil
}
