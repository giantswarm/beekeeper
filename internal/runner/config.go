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

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/internal/runner/login"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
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
	// the host's own ID token. A runner has a TokenFile or a Login.
	TokenFile string `json:"tokenFile,omitempty"`
	// Login logs the host in, so the runner's bearer is the host's ID token.
	Login *login.Config `json:"login,omitempty"`
	// Offer is the runner's offer, which it registers when it starts.
	Offer          *Offer            `json:"offer,omitempty"`
	ReadingsFile   string            `json:"readingsFile"`
	ExecutorConfig json.RawMessage   `json:"executorConfig,omitempty"`
	ContextFiles   map[string]string `json:"contextFiles,omitempty"`
	Git            Git               `json:"git,omitempty"`

	// path is the configuration file's.
	path string
}

// Offer is what a runner offers: a registration without its organization,
// name and ServiceAccount ([api.RegisterRequest]).
type Offer struct {
	Kind         v1alpha1.RunnerKind     `json:"kind,omitempty"`
	Slots        int32                   `json:"slots"`
	Focus        string                  `json:"focus,omitempty"`
	Purposes     []string                `json:"purposes,omitempty"`
	Harnesses    []api.Harness           `json:"harnesses,omitempty"`
	Capabilities []string                `json:"capabilities,omitempty"`
	Limits       v1alpha1.PressureLimits `json:"limits,omitempty"`
}

// Registration is the runner's own registration: its organization, name
// and offer.
func (c Config) Registration() api.RegisterRequest {
	req := api.RegisterRequest{Organization: c.Organization, Name: c.Name}
	if o := c.Offer; o != nil {
		req.Kind, req.Slots, req.Focus, req.Purposes = o.Kind, o.Slots, o.Focus, o.Purposes
		req.Harnesses, req.Capabilities, req.Limits = o.Harnesses, o.Capabilities, o.Limits
	}
	return req
}

// credentialFile is the file whose replacement renews the runner's bearer.
func (c Config) credentialFile() string {
	if c.Login != nil {
		return c.Login.File
	}
	return c.TokenFile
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
	cfg.path = path
	files := []*string{&cfg.TokenFile, &cfg.ReadingsFile}
	if l := cfg.Login; l != nil {
		if l.File == "" {
			l.File = "login.json"
		}
		files = append(files, &l.File, &l.CAFile)
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	if cfg.Git.Access, err = executor.ParseGitAccess(string(cfg.Git.Access)); err != nil {
		return cfg, fmt.Errorf("git.access: %w", err)
	}
	for _, file := range files {
		if *file != "" && !filepath.IsAbs(*file) {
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
	if (c.TokenFile == "") == (c.Login == nil) {
		return errors.New("set exactly one of tokenFile and login")
	}
	if c.Login != nil {
		if err := c.Login.Validate(); err != nil {
			return err
		}
	}
	if c.ReadingsFile == "" {
		return errors.New("readingsFile is required")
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
