package auth_test

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	clocktesting "k8s.io/utils/clock/testing"

	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/auth/authtest"
)

// tlsIssuer serves an issuer's discovery and keys over TLS on 127.0.0.1,
// with a CA bundle that trusts it. keysDown makes the keys answer 503.
func tlsIssuer(t *testing.T) (iss *authtest.Issuer, srv *httptest.Server, caFile string, keysDown *atomic.Bool) {
	t.Helper()
	iss = authtest.NewIssuer()
	keysDown = &atomic.Bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(iss.Discovery(iss.URL + "/keys"))
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		if keysDown.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(iss.JWKS())
	})
	srv = httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	iss.URL = srv.URL
	caFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return iss, srv, caFile, keysDown
}

func TestIssuerVerifierOverTLS(t *testing.T) {
	iss, _, caFile, keysDown := tlsIssuer(t)
	clk := clocktesting.NewFakePassiveClock(now)
	client, err := auth.HTTPClient(caFile)
	if err != nil {
		t.Fatal(err)
	}
	v := auth.NewIssuerVerifier(context.Background(), iss.URL, authtest.Audience, client, clk.Now)

	tok, err := v.Verify(context.Background(), iss.Principal(bbPrincipal, now.Add(time.Hour)))
	if err != nil {
		t.Fatalf("a token of a loopback issuer trusted by the CA bundle: %v", err)
	}
	if tok.Issuer != iss.URL || tok.Subject != auth.DexClientSubject(bbPrincipal) {
		t.Errorf("token = %+v", tok)
	}

	// The issuer rotated to a key whose set doesn't answer: try again later.
	rotated := authtest.NewIssuer()
	rotated.URL = iss.URL
	keysDown.Store(true)
	if _, err := v.Verify(context.Background(), rotated.Principal(bbPrincipal, now.Add(time.Hour))); !errors.Is(err, auth.ErrIssuerUnavailable) {
		t.Errorf("keys answering 503: error = %v, want ErrIssuerUnavailable", err)
	}
	keysDown.Store(false)
	if _, err := v.Verify(context.Background(), rotated.Principal(bbPrincipal, now.Add(time.Hour))); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("a key the issuer doesn't publish: error = %v, want ErrInvalidToken", err)
	}
}

func TestIssuerVerifierRefusals(t *testing.T) {
	iss, srv, _, _ := tlsIssuer(t)
	clk := clocktesting.NewFakePassiveClock(now)
	raw := iss.Principal(bbPrincipal, now.Add(time.Hour))

	// Without the CA bundle the issuer's certificate isn't trusted: a
	// configuration error, which no retry fixes.
	untrusted, err := auth.HTTPClient("")
	if err != nil {
		t.Fatal(err)
	}
	v := auth.NewIssuerVerifier(context.Background(), iss.URL, authtest.Audience, untrusted, clk.Now)
	if _, err := v.Verify(context.Background(), raw); !errors.Is(err, auth.ErrInvalidToken) || errors.Is(err, auth.ErrIssuerUnavailable) {
		t.Errorf("an untrusted issuer: error = %v, want ErrInvalidToken", err)
	}

	// An issuer that doesn't answer is unavailable.
	_, _, caFile, _ := tlsIssuer(t)
	client, err := auth.HTTPClient(caFile)
	if err != nil {
		t.Fatal(err)
	}
	url := srv.URL
	srv.Close()
	down := auth.NewIssuerVerifier(context.Background(), url, authtest.Audience, client, clk.Now)
	if _, err := down.Verify(context.Background(), raw); !errors.Is(err, auth.ErrIssuerUnavailable) {
		t.Errorf("a closed issuer: error = %v, want ErrIssuerUnavailable", err)
	}

	if _, err := auth.HTTPClient(filepath.Join(t.TempDir(), "missing.pem")); err == nil {
		t.Error("a missing CA bundle is accepted")
	}
}

func TestDiscoveryRetriesOnlyAnOutage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		wantErr   error
		wantCalls int32
	}{
		{"configuration refusal", http.StatusForbidden, auth.ErrInvalidToken, 1},
		{"Dex unavailable", http.StatusServiceUnavailable, auth.ErrIssuerUnavailable, 2},
		{"interrupted discovery", http.StatusOK, auth.ErrIssuerUnavailable, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iss := authtest.NewIssuer()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					if tc.status == http.StatusOK {
						w.Header().Set("Content-Length", "100")
						_, _ = w.Write([]byte("{"))
						return
					}
					http.Error(w, "discovery failed", tc.status)
					return
				}
				_, _ = w.Write(iss.Discovery(iss.URL + "/keys"))
			}))
			t.Cleanup(srv.Close)
			iss.URL = srv.URL
			client, err := auth.HTTPClient("")
			if err != nil {
				t.Fatal(err)
			}
			v := auth.NewIssuerVerifier(t.Context(), iss.URL, authtest.Audience, client, time.Now)
			if _, err := v.Discover(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("first discovery = %v, want %v", err, tc.wantErr)
			}
			_, err = v.Discover()
			if calls.Load() != tc.wantCalls || (tc.wantCalls == 2 && err != nil) || (tc.wantCalls == 1 && !errors.Is(err, tc.wantErr)) {
				t.Errorf("second discovery = %v, calls = %d", err, calls.Load())
			}
		})
	}
}
