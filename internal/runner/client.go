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

	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

type client struct {
	http *http.Client
	cfg  Config
	key  string
}

type responseError struct {
	path   string
	code   int
	reason string
}

func (e *responseError) Error() string {
	return fmt.Sprintf("%s returned %d %s", e.path, e.code, http.StatusText(e.code))
}

func isStatus(err error, code int) bool {
	var res *responseError
	return errors.As(err, &res) && res.code == code
}

// hostTokenRefused reports a refusal of the host token itself, which a
// renewed host token file ends.
func hostTokenRefused(err error) bool {
	var res *responseError
	return errors.As(err, &res) && res.code == http.StatusForbidden && res.reason == api.ReasonHostTokenInvalid
}

func retryable(err error) bool {
	var res *responseError
	return !errors.As(err, &res) || res.code >= 500 || res.code == http.StatusTooManyRequests || hostTokenRefused(err)
}

func (c client) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	token, err := ReadCredential(c.cfg.HostTokenFile)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.ServerURL, "/")+api.PathPrefix+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set(api.HostTokenHeader, token)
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
		if resp.StatusCode == http.StatusForbidden {
			var problem struct {
				Reason string `json:"reason"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&problem) == nil {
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
