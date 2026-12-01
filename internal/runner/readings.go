package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// Readings is the latest snapshot published by the host's pressure and
// subscription sources. Replacing it wakes an otherwise idle runner.
type Readings struct {
	Pressure *v1alpha1.Pressure `json:"pressure"`
	Usage    []api.UsageReport  `json:"usage,omitempty"`
}

type observations struct {
	pressure *v1alpha1.Pressure
	token    string
	usage    map[string]time.Time
}

func (o *observations) publish(ctx context.Context, c client) error {
	b, err := os.ReadFile(c.cfg.ReadingsFile) // #nosec G304 -- this is the host's configured input.
	if err != nil {
		return err
	}
	var next Readings
	if err := yaml.UnmarshalStrict(b, &next); err != nil {
		return err
	}
	if next.Pressure == nil {
		return errors.New("readingsFile requires a pressure observation")
	}
	token, err := c.bearer(ctx)
	if err != nil {
		return err
	}
	// A new observation timestamp alone doesn't change machine pressure.
	p := next.Pressure.DeepCopy()
	p.ObservedAt = nil
	if token != o.token || !apiequality.Semantic.DeepEqual(p, o.pressure) {
		if err := c.post(ctx, api.PathStatus, api.StatusReport{Pressure: *next.Pressure}, nil); err != nil {
			return err
		}
		o.pressure, o.token = p, token
	}
	for _, u := range next.Usage {
		if seen, ok := o.usage[u.Subscription]; ok && !u.ObservedAt.After(seen) {
			continue
		}
		if err := c.post(ctx, api.PathUsage, u, nil); err != nil {
			return err
		}
		o.usage[u.Subscription] = u.ObservedAt
	}
	return nil
}

// forget makes the next publish send every observation again.
func (o *observations) forget() {
	o.pressure, o.token = nil, ""
	clear(o.usage)
}

func fileChanged(e fsnotify.Event, path string) bool {
	// Kubernetes projected volumes rotate their ..data symlink, leaving
	// each visible file's own symlink in place.
	return e.Name == path || e.Name == filepath.Join(filepath.Dir(path), "..data")
}

func (c Config) inputEvent(e fsnotify.Event) bool {
	return fileChanged(e, c.credentialFile()) || fileChanged(e, c.ReadingsFile)
}

func (c Config) watch() (*fsnotify.Watcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{filepath.Dir(c.credentialFile()), filepath.Dir(c.ReadingsFile)} {
		if err := w.Add(dir); err != nil {
			_ = w.Close()
			return nil, err
		}
	}
	return w, nil
}
