package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// cacheHits sends the same request twice and returns the upstream call count.
func cacheHits(t *testing.T, status int, reqHeader, respHeader map[string]string) int {
	t.Helper()
	mw, err := Build(TypeCacheControl, context.Background(), []byte("duration: 1m"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	h := mw.Exec(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		for k, v := range respHeader {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, strconv.Itoa(calls))
	}))
	for range 2 {
		r := httptest.NewRequest(http.MethodGet, "/x", nil)
		for k, v := range reqHeader {
			r.Header.Set(k, v)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	return calls
}

func TestCacheControlStorage(t *testing.T) {
	type m = map[string]string
	tests := []struct {
		name      string
		status    int
		req, resp m
		calls     int
	}{
		{"plain", 200, nil, nil, 1},
		{"private", 200, nil, m{"Cache-Control": "private"}, 2},
		{"no-cache", 200, nil, m{"Cache-Control": "no-cache"}, 2},
		{"max-age=0", 200, nil, m{"Cache-Control": "max-age=0"}, 2},
		{"s-maxage=0", 200, nil, m{"Cache-Control": "public, s-maxage=0"}, 2},
		{"set-cookie", 200, nil, m{"Set-Cookie": "a=b"}, 2},
		{"vary", 200, nil, m{"Vary": "User-Agent"}, 2},
		{"vary encoding", 200, nil, m{"Vary": "Accept-Encoding"}, 1},
		{"server error", 500, nil, nil, 2},
		{"authorization", 200, m{"Authorization": "a"}, nil, 2},
		{"cookie", 200, m{"Cookie": "a=b"}, nil, 2},
		{"api key", 200, m{"X-API-Key": "a"}, nil, 2},
		{"authorization public", 200, m{"Authorization": "a"}, m{"Cache-Control": "public"}, 1},
		{"range", 200, m{"Range": "bytes=0-1"}, nil, 2},
		{"upgrade", 200, m{"Upgrade": "websocket"}, nil, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cacheHits(t, tc.status, tc.req, tc.resp); got != tc.calls {
				t.Errorf("upstream calls = %d, want %d", got, tc.calls)
			}
		})
	}
}

func TestCacheControlCredentialHeaders(t *testing.T) {
	mw, err := Build(TypeCacheControl, context.Background(), []byte("{duration: 1m, credential_headers: [x-token]}"))
	if err != nil {
		t.Fatal(err)
	}
	cc := mw.(*CacheControl)
	for name, want := range map[string]bool{"X-Token": true, "Cookie": true, "X-API-Key": false} {
		if got := cc.hasCredentials(http.Header{http.CanonicalHeaderKey(name): {"a"}}); got != want {
			t.Errorf("%s: %t, want %t", name, got, want)
		}
	}
}
