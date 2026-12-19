package registry

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"ocijet/internal/config"
)

// LoadDockerAuth is opt-in. A credential is bound to the original HTTPS
// registry, never a mirror or a registry specified by a redirect.
func (c *Client) LoadDockerAuth(registry, path string) error {
	direct := config.DirectMirror(registry)
	if c.Mirror.URL != direct.URL || !strings.HasPrefix(c.Mirror.URL, "https://") {
		return fmt.Errorf("credentials require a direct HTTPS registry connection")
	}
	if path == "" {
		dir := os.Getenv("DOCKER_CONFIG")
		if dir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			dir = filepath.Join(home, ".docker")
		}
		path = filepath.Join(dir, "config.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read Docker auth file: %w", err)
	}
	var cfg struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("invalid Docker auth file")
	}
	keys := []string{registry, "https://" + registry, "https://" + registry + "/v1/"}
	if registry == "docker.io" {
		keys = append(keys, "https://index.docker.io/v1/", "registry-1.docker.io")
	}
	for _, key := range keys {
		auth := cfg.Auths[key].Auth
		if auth == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(auth)
		user, pass, ok := strings.Cut(string(raw), ":")
		if err != nil || !ok || user == "" || pass == "" {
			return fmt.Errorf("invalid auth entry for %s", registry)
		}
		c.basic = "Basic " + base64.StdEncoding.EncodeToString(raw)
		return nil
	}
	return fmt.Errorf("missing inline Docker auth for %s (credential helpers are not read)", registry)
}

func (c *Client) tokenAuth(realm string) (string, error) {
	if c.basic == "" {
		return "", nil
	}
	u, err := url.Parse(realm)
	if err == nil && u.Scheme == "https" && u.User == nil {
		origin := "https://" + u.Host
		if origin == c.Mirror.URL || (c.Mirror.URL == "https://registry-1.docker.io" && origin == "https://auth.docker.io") {
			return c.basic, nil
		}
	}
	return "", fmt.Errorf("refusing to send credentials to a different token service")
}
