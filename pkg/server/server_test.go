package server

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gabrielopesantos/reverse-proxy/pkg/config"
	"github.com/gabrielopesantos/reverse-proxy/pkg/middleware"
)

func TestRegisterRoutes(t *testing.T) {
	tests := []struct {
		name    string
		routes  []string
		want    map[string]string // request path to route; "" means 404
		skipped int
	}{
		{"prefix", []string{"/api", "/both", "/both/", "/"}, map[string]string{
			"/api": "/api", "/api/users": "/api", "/apix": "/", "/both": "/both", "/both/x": "/both/",
		}, 0},
		{"method conflict", []string{"GET /api", "/api/x"}, map[string]string{
			"/api": "GET /api", "/api/x": "/api/x", "/api/x/y": "/api/x",
		}, 1},
		{"wildcard conflict", []string{"/a/{x}", "/{y}/b/c"}, map[string]string{
			"/a/1": "/a/{x}", "/z/b/c": "/{y}/b/c",
		}, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handlers := map[string]http.Handler{}
			for _, route := range tc.routes {
				handlers[route] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Route", route) })
			}
			mux := http.NewServeMux()
			skipped, err := registerRoutes(mux, handlers)
			if err != nil {
				t.Fatal(err)
			}
			if len(skipped) != tc.skipped {
				t.Errorf("skipped %v, want %d", skipped, tc.skipped)
			}
			for path, want := range tc.want {
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				if got := w.Header().Get("Route"); got != want {
					t.Errorf("%s served by %q, want %q", path, got, want)
				}
			}
		})
	}
	if _, err := registerRoutes(http.NewServeMux(), map[string]http.Handler{"no-slash": http.NotFoundHandler()}); err == nil {
		t.Error("invalid route accepted")
	}
}

func TestFlushThroughPrometheus(t *testing.T) {
	wrap, cleanup, err := NewAccessLog(config.LogOutput(t.TempDir()+"/access.log"), config.AccessLogFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	prom, err := middleware.Build(middleware.TypePrometheus, context.Background(), []byte("route: /x"))
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	wrap(prom.Exec(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
	}))).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if !w.Flushed {
		t.Error("flush did not reach the client")
	}
}

type closeCounter struct{ closed *atomic.Int32 }

func (closeCounter) Init(context.Context) error          { return nil }
func (closeCounter) Exec(next http.Handler) http.Handler { return next }
func (c closeCounter) Close() error                      { c.closed.Add(1); return nil }

// A rejected reload must keep the old routes, release what was built for the
// new ones, and show on /healthz until the file is good again.
func TestRejectedReload(t *testing.T) {
	var built, closed atomic.Int32
	middleware.Register("close_counter", middleware.PhaseObserve, func(context.Context, []byte) (middleware.Middleware, error) {
		built.Add(1)
		return closeCounter{&closed}, nil
	})
	path := t.TempDir() + "/config.yaml"
	write := func(s string) {
		// Rename, so that the watcher never sees a half-written file.
		if err := os.WriteFile(path+".tmp", []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	const route = ": {upstreams: ['http://127.0.0.1:1'], middleware: [close_counter: {}]}\n"
	const good = "routes:\n  /ok" + route
	write(good)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg, err := config.LoadConfig(ctx, &config.BootstrapConfig{ConfigPath: path, ReloadInterval: 10 * time.Millisecond}, logger)
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, WithLogger(logger), WithAddress("127.0.0.1:0"))
	served := make(chan error, 1)
	go func() { served <- s.ListenAndServe(ctx) }()
	time.Sleep(100 * time.Millisecond) // let the server register its reload callback
	go func() { _ = cfg.Watch(ctx, logger) }()

	waitFor := func(want int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			w := httptest.NewRecorder()
			s.healthzHandler(w, nil)
			if w.Code == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("healthz = %d (%s), want %d", w.Code, w.Body, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor(http.StatusOK)
	for _, bad := range []string{"", "routes: [", good + "  no-slash" + route} {
		write(bad)
		waitFor(http.StatusServiceUnavailable)
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ok", nil))
		if w.Code != http.StatusBadGateway { // the upstream is down; 404 means the route is gone
			t.Errorf("old route: status %d", w.Code)
		}
		if live := built.Load() - closed.Load(); live != 1 {
			t.Errorf("%d middleware live after rejected reload, want 1", live)
		}
		write(good)
		waitFor(http.StatusOK)
	}
	cancel()
	if err := <-served; err != nil {
		t.Error(err)
	}
}

func TestAccessLogAllowsUpgradeAndFlush(t *testing.T) {
	wrap, cleanup, err := NewAccessLog(config.LogOutput(t.TempDir()+"/access.log"), config.AccessLogFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	s := httptest.NewServer(wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flush" {
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\n\r\n")
	})))
	defer s.Close()

	resp, err := http.Get(s.URL + "/flush")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	conn, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "HTTP/1.1 101 Switching Protocols\r\n" {
		t.Fatalf("status line %q, err %v", line, err)
	}
}
