package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
