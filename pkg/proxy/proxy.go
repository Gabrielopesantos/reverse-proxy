package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/gabrielopesantos/reverse-proxy/pkg/balancer"
	"github.com/gabrielopesantos/reverse-proxy/pkg/metrics"
)

const (
	defaultHealthCheckInterval = 5 * time.Second
	healthProbeTimeout         = 3 * time.Second

	transportMaxIdleConns          = 1024
	transportMaxIdleConnsPerHost   = 256
	transportMaxConnsPerHost       = 0 // unlimited
	transportIdleConnTimeout       = 90 * time.Second
	transportTLSHandshakeTimeout   = 5 * time.Second
	transportExpectContinueTimeout = 1 * time.Second
	transportResponseHeaderTimeout = 30 * time.Second

	dialerTimeout   = 5 * time.Second
	dialerKeepAlive = 30 * time.Second
)

// healthCheckClient is shared across all health probes. DisableKeepAlives
// ensures each probe opens a fresh connection (no stale pool entries).
var healthCheckClient = &http.Client{
	Timeout: healthProbeTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{DisableKeepAlives: true},
}

// proxyTransport is shared across all upstream reverse proxies. http.Transport
// pools connections per host:port internally, so a single shared instance
// gives correct isolation while letting us tune limits once.
//
// DisableCompression: a reverse proxy should pass bytes through untouched;
// transparent gzip would force decode-and-reencode and break Content-Length.
var proxyTransport http.RoundTripper = func() http.RoundTripper {
	t := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          transportMaxIdleConns,
		MaxIdleConnsPerHost:   transportMaxIdleConnsPerHost,
		MaxConnsPerHost:       transportMaxConnsPerHost,
		IdleConnTimeout:       transportIdleConnTimeout,
		TLSHandshakeTimeout:   transportTLSHandshakeTimeout,
		ExpectContinueTimeout: transportExpectContinueTimeout,
		ResponseHeaderTimeout: transportResponseHeaderTimeout,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		DialContext: (&net.Dialer{
			Timeout:   dialerTimeout,
			KeepAlive: dialerKeepAlive,
		}).DialContext,
	}
	return t
}()

type Proxy struct {
	// Hosts maps upstream URLs to httputil.ReverseProxy instances.
	hosts map[string]*httputil.ReverseProxy

	// Load balancer used to select an upstream for each request.
	lb balancer.Balancer

	// Health check interval and path.
	hcInterval time.Duration
	hcPath     string

	logger   *slog.Logger
	ctx      context.Context
	cancel   context.CancelFunc
	inflight sync.WaitGroup
}

// buildUpstreams parses each upstream URL, creates an httputil.ReverseProxy
// with forwarded-header injection, and returns both the proxy map and an
// initial health map (all false until probed).
func buildUpstreams(upstreams []string) (map[string]*httputil.ReverseProxy, map[string]bool, error) {
	hostRevProxyMap := make(map[string]*httputil.ReverseProxy, len(upstreams))
	hostHealthMap := make(map[string]bool, len(upstreams))
	for _, host := range upstreams {
		if host == "" {
			return nil, nil, fmt.Errorf("invalid empty upstream host in route")
		}
		upstreamURL, err := url.Parse(host)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse upstream url '%s': %w", host, err)
		}
		target := upstreamURL // capture for closure
		reverseProxy := httputil.NewSingleHostReverseProxy(target)
		reverseProxy.Transport = proxyTransport
		// NOTE: Director needs to be explicity set as nil otherwise proxy complains
		reverseProxy.Director = nil
		reverseProxy.Rewrite = func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			injectForwardedHeaders(req)
		}
		hostHealthMap[host] = false
		hostRevProxyMap[host] = reverseProxy
	}
	return hostRevProxyMap, hostHealthMap, nil
}

func New(ctx context.Context, upstreams []string, opts ...Option) (*Proxy, error) {
	o := &options{
		lbStrategy: balancer.Random,
		hcInterval: defaultHealthCheckInterval,
		hcPath:     "/",
		logger:     slog.Default(),
	}
	for _, opt := range opts {
		opt(o)
	}
	// Routes without healthcheck_interval_seconds pass 0.
	if o.hcInterval <= 0 {
		o.hcInterval = defaultHealthCheckInterval
	}
	if o.hcPath == "" {
		o.hcPath = "/"
	}

	hosts, hostsHealth, err := buildUpstreams(upstreams)
	if err != nil {
		return nil, err
	}

	pCtx, cancel := context.WithCancel(ctx)
	p := &Proxy{
		logger:     o.logger,
		ctx:        pCtx,
		cancel:     cancel,
		hcPath:     o.hcPath,
		hcInterval: o.hcInterval,
	}

	// Probe all upstreams concurrently so the balancer starts with accurate
	// health state instead of treating every host as unhealthy for up to hcInterval.
	var mu sync.Mutex
	var wg sync.WaitGroup
	// Range over the slice: the goroutines write to hostsHealth.
	for _, host := range upstreams {
		wg.Add(1)
		go func(h string) {
			defer wg.Done()
			err := probeUpstream(h, p.hcPath)
			p.logHealth(h, err)
			mu.Lock()
			hostsHealth[h] = err == nil
			mu.Unlock()
		}(host)
	}
	wg.Wait()

	p.hosts = hosts
	p.lb = balancer.New(o.lbStrategy, hostsHealth, o.weights)

	p.startHealthChecks(hostsHealth)

	return p, nil
}

// Stop cancels the health-check goroutines. Call Drain to wait for in-flight
// requests to finish before discarding the proxy.
func (p *Proxy) Stop() {
	p.cancel()
}

// Drain blocks until all in-flight requests complete or ctx is cancelled.
func (p *Proxy) Drain(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		p.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.inflight.Add(1)
	defer p.inflight.Done()

	host, err := p.lb.BalanceFor(r)
	if err != nil {
		p.logger.Error("no healthy upstream available", "path", r.URL.Path, "err", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	if rel, ok := p.lb.(balancer.Releaser); ok {
		defer rel.Release(host)
	}

	p.hosts[host].ServeHTTP(w, r)
}

func (p *Proxy) startHealthChecks(initial map[string]bool) {
	for host, healthy := range initial {
		gauge := 0.0
		if healthy {
			gauge = 1
		}
		metrics.UpstreamHealth.WithLabelValues(host).Set(gauge)
		go p.healthCheck(host, healthy)
	}
}

func (p *Proxy) healthCheck(hostAddr string, prevHealthy bool) {
	ticker := time.NewTicker(p.hcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
			err := probeUpstream(hostAddr, p.hcPath)
			alive := err == nil
			if hs, ok := p.lb.(balancer.HealthSetter); ok {
				if alive && !prevHealthy {
					hs.SetHealthStatus(hostAddr, true)
					metrics.UpstreamHealth.WithLabelValues(hostAddr).Set(1)
					p.logHealth(hostAddr, nil)
				} else if !alive && prevHealthy {
					hs.SetHealthStatus(hostAddr, false)
					metrics.UpstreamHealth.WithLabelValues(hostAddr).Set(0)
					p.logHealth(hostAddr, err)
				}
			}
			prevHealthy = alive
		}
	}
}

// logHealth reports the first probe result of an upstream and every later change.
func (p *Proxy) logHealth(host string, err error) {
	if err != nil {
		p.logger.Warn("upstream unhealthy", "host", host, "err", err)
		return
	}
	p.logger.Debug("upstream healthy", "host", host)
}

// injectForwardedHeaders sets X-Forwarded-For, X-Real-IP, and X-Forwarded-Proto
// on the outbound request so upstreams can identify the original client.
func injectForwardedHeaders(proxyReq *httputil.ProxyRequest) {
	clientIP, _, err := net.SplitHostPort(proxyReq.In.RemoteAddr)
	if err != nil {
		clientIP = proxyReq.In.RemoteAddr
	}

	// Append rather than concat: net/http joins multi-value headers with ", "
	// on the wire, saving a per-request string allocation.
	proxyReq.In.Header["X-Forwarded-For"] = append(proxyReq.In.Header["X-Forwarded-For"], clientIP)

	if proxyReq.In.Header.Get("X-Real-IP") == "" {
		proxyReq.In.Header.Set("X-Real-IP", clientIP)
	}

	scheme := "http"
	if proxyReq.In.TLS != nil {
		scheme = "https"
	}
	proxyReq.In.Header.Set("X-Forwarded-Proto", scheme)
}

// probeUpstream performs an HTTP GET to path on hostAddr and returns nil when
// the response status is below 500. Any 1xx–4xx is treated as healthy (the
// application is reachable and processing requests). A connection error,
// timeout, or 5xx means the upstream is unhealthy.
func probeUpstream(hostAddr, path string) error {
	u, err := url.Parse(hostAddr)
	if err != nil {
		return err
	}
	if u.Host == "" {
		return fmt.Errorf("upstream url %q has no host", hostAddr)
	}
	u.Path = path
	resp, err := healthCheckClient.Get(u.String())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("health check returned status %d", resp.StatusCode)
	}
	return nil
}
