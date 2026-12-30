package proxy

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestForwardedHeaders(t *testing.T) {
	got := make(chan http.Header, 1)
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/x" {
			got <- r.Header
		}
	}))
	defer up.Close()

	// The peer is 192.0.2.1. A trusted chain is: client 203.0.113.5, proxy 10.0.0.1, peer.
	inbound := map[string]string{
		"X-Forwarded-For":   "6.6.6.6, 203.0.113.5, 10.0.0.1",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Host":  "public.example",
		"X-Real-IP":         "6.6.6.6",
	}
	tests := []struct {
		name    string
		trusted []netip.Prefix
		want    map[string]string
	}{
		{"untrusted peer", nil, map[string]string{
			"X-Forwarded-For":   "192.0.2.1",
			"X-Forwarded-Proto": "http",
			"X-Forwarded-Host":  "example.com",
			"X-Real-IP":         "192.0.2.1",
		}},
		{"trusted peer", []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("10.0.0.0/8")}, map[string]string{
			"X-Forwarded-For":   "6.6.6.6, 203.0.113.5, 10.0.0.1, 192.0.2.1",
			"X-Forwarded-Proto": "https",
			"X-Forwarded-Host":  "public.example",
			"X-Real-IP":         "203.0.113.5",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := New(context.Background(), []string{up.URL}, WithTrustedProxies(tc.trusted))
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()
			r := httptest.NewRequest(http.MethodGet, "/x", nil)
			for k, v := range inbound {
				r.Header.Set(k, v)
			}
			p.ServeHTTP(httptest.NewRecorder(), r)
			h := <-got
			for name, want := range tc.want {
				if h.Get(name) != want {
					t.Errorf("%s = %q, want %q", name, h.Get(name), want)
				}
			}
		})
	}
}

// An upstream that dies before the first periodic probe must still be removed.
func TestUpstreamDiesBeforeFirstProbe(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	p, err := New(context.Background(), []string{up.URL}, WithHealthCheckInterval(10*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	up.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := p.lb.BalanceFor(httptest.NewRequest(http.MethodGet, "/", nil)); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("dead upstream still healthy")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A route that omits healthcheck_interval_seconds passes 0, which must not panic.
func TestZeroHealthCheckIntervalUsesDefault(t *testing.T) {
	p, err := New(context.Background(), []string{"http://127.0.0.1:1"}, WithHealthCheckInterval(0))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if p.hcInterval != defaultHealthCheckInterval {
		t.Errorf("interval = %s", p.hcInterval)
	}
}

func TestFirstProbeIsLogged(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer up.Close()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	p, err := New(context.Background(), []string{up.URL}, WithLogger(logger), WithHealthCheckInterval(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if out := buf.String(); !strings.Contains(out, "upstream unhealthy") || !strings.Contains(out, "status 503") {
		t.Errorf("log = %q", out)
	}
}
