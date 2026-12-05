package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type tokenEntry struct {
	token     string
	expiresAt time.Time
}

type authCache struct {
	mu      sync.RWMutex
	entries map[string]tokenEntry
}

func newAuthCache() *authCache {
	return &authCache{entries: make(map[string]tokenEntry)}
}

func (a *authCache) get(key string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	e, ok := a.entries[key]
	if !ok || time.Now().After(e.expiresAt) {
		return ""
	}
	return e.token
}

func (a *authCache) set(key, token string, ttl time.Duration) {
	if ttl <= 0 {
		ttl = 4 * time.Minute
	}
	a.mu.Lock()
	a.entries[key] = tokenEntry{
		token:     token,
		expiresAt: time.Now().Add(ttl),
	}
	a.mu.Unlock()
}

type bearerChallenge struct {
	realm   string
	service string
	scope   string
}

func parseBearerChallenge(header string) (bearerChallenge, error) {
	h := strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return bearerChallenge{}, fmt.Errorf("unsupported auth scheme: %q", header)
	}
	rest := strings.TrimSpace(h[len("bearer "):])
	var ch bearerChallenge

	// Parse comma-separated key="value" pairs
	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, ", ")
		if rest == "" {
			break
		}
		eq := strings.IndexByte(rest, '=')
		if eq == -1 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = rest[eq+1:]
		var val string
		if len(rest) > 0 && rest[0] == '"' {
			rest = rest[1:]
			end := strings.IndexByte(rest, '"')
			if end == -1 {
				val = rest
				rest = ""
			} else {
				val = rest[:end]
				rest = rest[end+1:]
			}
		} else {
			end := strings.IndexByte(rest, ',')
			if end == -1 {
				val = strings.TrimSpace(rest)
				rest = ""
			} else {
				val = strings.TrimSpace(rest[:end])
				rest = rest[end+1:]
			}
		}
		switch key {
		case "realm":
			ch.realm = val
		case "service":
			ch.service = val
		case "scope":
			ch.scope = val
		}
	}

	if ch.realm == "" {
		return bearerChallenge{}, fmt.Errorf("bearer challenge missing realm: %q", header)
	}
	return ch, nil
}

func fetchBearerToken(ctx context.Context, client *http.Client, ch bearerChallenge) (string, time.Duration, error) {
	u, err := url.Parse(ch.realm)
	if err != nil {
		return "", 0, err
	}
	q := u.Query()
	if ch.service != "" {
		q.Set("service", ch.service)
	}
	if ch.scope != "" {
		q.Set("scope", ch.scope)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "ocijet/0.1")

	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}

	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", 0, err
	}
	tok := payload.Token
	if tok == "" {
		tok = payload.AccessToken
	}
	if tok == "" {
		return "", 0, fmt.Errorf("empty token in auth response")
	}

	ttl := 4 * time.Minute
	if payload.ExpiresIn > 30 {
		ttl = time.Duration(payload.ExpiresIn-20) * time.Second
	}
	return tok, ttl, nil
}
