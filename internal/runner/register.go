package runner

import (
	"context"

	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// register registers the runner's offer with its own credential.
func (p *process) register(ctx context.Context) error {
	var res api.RegisterResponse
	if err := p.post(ctx, api.PathRegister, p.cfg.Registration(), &res); err != nil {
		return err
	}
	p.log.Info("runner registered", "runner", res.Runner, "created", res.Created)
	return nil
}

// Register registers a runner, or updates the registered one, with the
// configuration's credential: normally its login, the host.
func Register(ctx context.Context, cfg Config, req api.RegisterRequest) (api.RegisterResponse, error) {
	var res api.RegisterResponse
	c, err := newClient(cfg)
	if err != nil {
		return res, err
	}
	defer c.http.CloseIdleConnections()
	err = c.post(ctx, api.PathRegister, req, &res)
	return res, err
}

// Deregister deregisters a runner of the configuration's organization with
// the configuration's credential.
func Deregister(ctx context.Context, cfg Config, name string) error {
	c, err := newClient(cfg)
	if err != nil {
		return err
	}
	defer c.http.CloseIdleConnections()
	return c.post(ctx, api.PathDeregister, api.DeregisterRequest{Organization: cfg.Organization, Runner: name}, nil)
}
