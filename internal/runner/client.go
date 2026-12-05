package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/giantswarm/beekeeper/internal/runner/login"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// reasonLoginRequired is a host whose login lapsed: a new login ends it.
const reasonLoginRequired = "login_required"

// reasonRefreshFailed is a refresh of the host's login that the issuer
// failed. It may pass, and a new login ends it.
const reasonRefreshFailed = "login_refresh_failed"

type client struct {
	http *http.Client
	cfg  Config
	// bearer is the runner's current token for Beekeeper.
	bearer func(context.Context) (string, error)
}

func newClient(cfg Config) (client, error) {
	c := client{
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		cfg:  cfg,
	}
	if cfg.Login == nil {
		c.bearer = func(context.Context) (string, error) { return ReadCredential(cfg.TokenFile) }
		return c, nil
	}
	source, err := login.NewSource(*cfg.Login)
	if err != nil {
		return client{}, err
	}
	c.bearer = source.Token
	return c, nil
}

// responseError is a response that isn't a success, with its problem's
// detail and reason.
type responseError struct {
	path   string
	code   int
	reason string
	detail string
}

func (e *responseError) Error() string {
	msg := fmt.Sprintf("%s returned %d %s", e.path, e.code, http.StatusText(e.code))
	if e.detail != "" {
		msg += ": " + e.detail
	}
	return msg
}

func isStatus(err error, code int) bool {
	var res *responseError
	return errors.As(err, &res) && res.code == code
}

// tokenRefused returns the reason of a refusal of the runner's token or
// registration, which a renewed token file, a new login or a registration
// ends.
func tokenRefused(err error) (string, bool) {
	switch {
	case errors.Is(err, login.ErrLoginRequired):
		return reasonLoginRequired, true
	case errors.Is(err, login.ErrRefreshFailed):
		return reasonRefreshFailed, true
	}
	var res *responseError
	if !errors.As(err, &res) || res.code != http.StatusForbidden {
		return "", false
	}
	switch res.reason {
	case api.ReasonTokenInvalid, api.ReasonTokenExpired, api.ReasonNotRegistered:
		return res.reason, true
	}
	return "", false
}

func retryable(err error) bool {
	var res *responseError
	_, refused := tokenRefused(err)
	return !errors.As(err, &res) || res.code >= 500 || res.code == http.StatusTooManyRequests || refused
}

func (c client) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	token, err := c.bearer(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.ServerURL, "/")+api.PathPrefix+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(api.RunnerHeader, c.cfg.Organization+"/"+c.cfg.Name)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req) // #nosec G704 -- configured by the runner host, never by an offer.
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer func() { _ = resp.Body.Close() }()
		refusal := &responseError{path: path, code: resp.StatusCode}
		var problem struct {
			Detail string `json:"detail"`
			Reason string `json:"reason"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&problem) == nil {
			refusal.detail = problem.Detail
			if resp.StatusCode == http.StatusForbidden {
				refusal.reason = problem.Reason
			}
		}
		return nil, refusal
	}
	return resp, nil
}

func (c client) post(ctx context.Context, path string, v any, reply any) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	resp, err := c.request(ctx, http.MethodPost, path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body := io.LimitReader(resp.Body, 1<<16)
	if reply != nil {
		return json.NewDecoder(body).Decode(reply)
	}
	_, err = io.Copy(io.Discard, body)
	return err
}
