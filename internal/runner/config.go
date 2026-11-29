// Package runner runs sessions as the host of a registered Beekeeper runner.
package runner

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/yaml"
)

// Config names the coordinator and files owned by this runner's host.
type Config struct {
	ServerURL     string `json:"serverURL"`
	KeyFile       string `json:"keyFile"`
	HostTokenFile string `json:"hostTokenFile"`
	ReadingsFile  string `json:"readingsFile"`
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
	for _, file := range []*string{&cfg.KeyFile, &cfg.HostTokenFile, &cfg.ReadingsFile} {
		if !filepath.IsAbs(*file) {
			*file = filepath.Join(filepath.Dir(path), *file)
		}
	}
	return cfg, nil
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
	if c.KeyFile == "" || c.HostTokenFile == "" || c.ReadingsFile == "" {
		return errors.New("keyFile, hostTokenFile and readingsFile are required")
	}
	return nil
}

func credential(path string) (string, error) {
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
