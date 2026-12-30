package balancer

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestIPHashIgnoresClientHeaders(t *testing.T) {
	b := NewIPHashBalancer(map[string]bool{"a": true, "b": true, "c": true})
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	want, _ := b.BalanceFor(r)
	for i := range 20 {
		ip := "10.0.0." + strconv.Itoa(i)
		r.Header.Set("X-Real-IP", ip)
		r.Header.Set("X-Forwarded-For", ip)
		if got, _ := b.BalanceFor(r); got != want {
			t.Fatalf("headers changed the upstream: %q, want %q", got, want)
		}
	}
}
