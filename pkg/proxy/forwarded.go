package proxy

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"slices"
	"strings"
)

// trustedProxies lists the peers whose forwarded headers are kept.
type trustedProxies []netip.Prefix

func (t trustedProxies) contains(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	return slices.ContainsFunc(t, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// setForwardedHeaders sets the X-Forwarded-* and X-Real-IP headers on the
// outbound request so upstreams can identify the original client. Inbound
// values are used only if the peer is a trusted proxy; anyone else could have
// made them up.
func (t trustedProxies) setForwardedHeaders(req *httputil.ProxyRequest) {
	peer := hostOnly(req.In.RemoteAddr)
	if !t.contains(peer) {
		// ReverseProxy already stripped the inbound X-Forwarded-* from Out.
		req.SetXForwarded()
		req.Out.Header.Set("X-Real-IP", peer)
		return
	}

	req.Out.Header["X-Forwarded-For"] = slices.Clone(req.In.Header["X-Forwarded-For"])
	req.SetXForwarded()
	for _, name := range []string{"X-Forwarded-Proto", "X-Forwarded-Host"} {
		if v := req.In.Header.Get(name); v != "" {
			req.Out.Header.Set(name, v)
		}
	}
	req.Out.Header.Set("X-Real-IP", t.realIP(req.In.Header, peer))
}

// realIP returns the client address that the trusted proxies recorded: the
// first X-Forwarded-For entry from the right that is not itself a trusted
// proxy. X-Real-IP is used only without X-Forwarded-For, because some load
// balancers pass a client-supplied X-Real-IP through.
func (t trustedProxies) realIP(h http.Header, peer string) string {
	xff := strings.Join(h.Values("X-Forwarded-For"), ",")
	if xff == "" {
		if ip := hostOnly(strings.TrimSpace(h.Get("X-Real-IP"))); net.ParseIP(ip) != nil {
			return ip
		}
		return peer
	}
	client := peer
	entries := strings.Split(xff, ",")
	for i := len(entries) - 1; i >= 0; i-- {
		ip := hostOnly(strings.TrimSpace(entries[i]))
		if net.ParseIP(ip) == nil {
			break
		}
		client = ip
		if !t.contains(ip) {
			break
		}
	}
	return client
}

// hostOnly removes the port from addr, if there is one.
func hostOnly(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}
