// Package runner runs sessions as the host of a registered Beekeeper runner.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/giantswarm/beekeeper/internal/executor"
)

// Config names the coordinator, the registered runner and files owned by
// this runner's host.
type Config struct {
	ServerURL string `json:"serverURL"`
	// Organization and Name are the registered runner this process is.
	Organization string `json:"organization"`
	Name         string `json:"name"`
	// TokenFile holds the runner's bearer for Beekeeper, read on every
	// request: a projected ServiceAccount token for a cluster runner, or
	// the host's own ID token.
	TokenFile      string            `json:"tokenFile"`
	ReadingsFile   string            `json:"readingsFile"`
	ExecutorConfig json.RawMessage   `json:"executorConfig,omitempty"`
	ContextFiles   map[string]string `json:"contextFiles,omitempty"`
	Git            Git               `json:"git,omitempty"`
}

// Git bounds the host's git power in this runner's sessions.
type Git struct {
	// Access is none (the default), read or write.
	Access executor.GitAccess `json:"access,omitempty"`
}

func Load(path string) (Config, error) {
	var cfg Config
	b, err := os.ReadFile(path) // #nosec G304 -- the host selects this config file.
	if err != nil {
		return cfg, err
	}
	if err := yaml.UnmarshalStrict(b, &cfg); err != nil {
		return cfg, err
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	if cfg.Git.Access, err = executor.ParseGitAccess(string(cfg.Git.Access)); err != nil {
		return cfg, fmt.Errorf("git.access: %w", err)
	}
	for _, file := range []*string{&cfg.TokenFile, &cfg.ReadingsFile} {
		if !filepath.IsAbs(*file) {
			*file = filepath.Join(filepath.Dir(path), *file)
		}
	}
	for ref, file := range cfg.ContextFiles {
		if file == "" || ref == "" {
			return cfg, errors.New("contextFiles requires a nonempty reference and path")
		}
		if !filepath.IsAbs(file) {
			cfg.ContextFiles[ref] = filepath.Join(filepath.Dir(path), file)
		}
	}
	return cfg, nil
}

// ResolveContext reads only a bundle explicitly mapped by the host.
func (c Config) ResolveContext(_ context.Context, ref string) (json.RawMessage, error) {
	path, ok := c.ContextFiles[ref]
	if !ok {
		return nil, errors.New("unknown context bundle reference")
	}
	return os.ReadFile(path) // #nosec G304 -- only host-configured paths are read.
}

func (c Config) validate() error {
	u, err := url.Parse(c.ServerURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("serverURL must be an absolute server URL without credentials, query or fragment")
	}
	localHTTP := u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())
	if u.Scheme != "https" && !localHTTP {
		return errors.New("serverURL requires HTTPS, or HTTP on loopback")
	}
	if c.Organization == "" || c.Name == "" || strings.Contains(c.Name, "/") {
		return errors.New("organization and name must name the registered runner")
	}
	if c.TokenFile == "" || c.ReadingsFile == "" {
		return errors.New("tokenFile and readingsFile are required")
	}
	return nil
}

// ReadCredential reads a single host-owned credential file.
func ReadCredential(path string) (string, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- host-supplied credential file.
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if v == "" || strings.ContainsAny(v, "\r\n\t ") {
		return "", fmt.Errorf("invalid credential in %s", path)
	}
	return v, nil
}
