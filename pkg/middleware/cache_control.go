package middleware

import (
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	utils "github.com/gabrielopesantos/reverse-proxy/pkg/utilities/cache"
)

func init() {
	RegisterYAML(TypeCacheControl, PhaseCache, func() *CacheControl { return &CacheControl{} })
}

// defaultMaxCacheBodyBytes caps the per-response buffer when MaxBodyBytes is
// not configured. 1 MiB keeps a single oversize response from anchoring tens
// of MB of heap waiting for eviction.
const (
	defaultMaxCacheBodyBytes = 1 << 20
	defaultMaxCacheItems     = 200
	cacheKeyBufInitialCap    = 256
)

type CacheControl struct {
	Duration     string `yaml:"duration"`
	durationTime time.Duration

	MaxItems     uint `yaml:"max_items"`
	MaxBodyBytes int  `yaml:"max_body_bytes,omitempty"`
	// CredentialHeaders names request headers that identify a user, in addition
	// to Authorization and Cookie. Defaults to X-API-Key when omitted.
	CredentialHeaders []string `yaml:"credential_headers"`

	cache  *utils.SizeLimitedCache
	logger *slog.Logger
}

// bufferPool recycles capture buffers so cache-eligible responses don't
// allocate a fresh bytes.Buffer per request.
var bufferPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// keyBufPool recycles []byte slices used to assemble the pre-hash cache key.
var keyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, cacheKeyBufInitialCap)
		return &b
	},
}

func (cc *CacheControl) Init(ctx context.Context) error {
	cc.logger = LoggerFromContext(ctx)
	timeDuration, err := time.ParseDuration(cc.Duration)
	if err != nil {
		return fmt.Errorf("cache_control: invalid duration %q: %w", cc.Duration, err)
	}
	cc.durationTime = timeDuration

	maxItems := cc.MaxItems
	if maxItems == 0 {
		maxItems = defaultMaxCacheItems
	}
	cc.cache = utils.NewSizeLimitedCache(maxItems)

	if cc.CredentialHeaders == nil {
		cc.CredentialHeaders = []string{"X-API-Key"}
	}

	if cc.MaxBodyBytes <= 0 {
		cc.MaxBodyBytes = defaultMaxCacheBodyBytes
	}

	return nil
}

func (cc *CacheControl) Exec(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			r.Header.Get("Upgrade") != "" || r.Header.Get("Range") != "" {
			next.ServeHTTP(w, r)
			return
		}

		reqCC := parseCacheControl(r.Header)

		if reqCC.noStore {
			next.ServeHTTP(w, r)
			return
		}

		hasCredentials := cc.hasCredentials(r.Header)
		cacheKey := buildCacheKey(r)

		if !reqCC.noCache {
			if cached := cc.cache.GetResponse(cacheKey); cached != nil && (cached.Shared || !hasCredentials) {
				writeCachedResponse(w, cached)
				return
			}
		}

		buf := bufferPool.Get().(*bytes.Buffer)
		buf.Reset()
		// The buffer goes back to the pool on every path; cached entries hold
		// their own copy of the body.
		defer bufferPool.Put(buf)

		crw := &captureResponseWriter{
			ResponseWriter: w,
			statusCode:     http.StatusOK,
			body:           buf,
			max:            cc.MaxBodyBytes,
		}
		next.ServeHTTP(crw, r)

		respCC := parseCacheControl(crw.Header())
		shared := respCC.public || respCC.sMaxAge > 0
		if crw.overflow || (hasCredentials && !shared) || !isStorable(crw.statusCode, crw.Header(), respCC) {
			return
		}

		// s-maxage takes precedence over max-age in a shared cache.
		ttl := cc.durationTime
		switch {
		case respCC.sMaxAge > 0:
			ttl = time.Duration(respCC.sMaxAge) * time.Second
		case respCC.maxAge > 0:
			ttl = time.Duration(respCC.maxAge) * time.Second
		}

		cc.cache.CacheResponse(cacheKey, &utils.CachedResponse{
			StatusCode: crw.statusCode,
			Headers:    map[string][]string(crw.Header().Clone()),
			Body:       append([]byte(nil), crw.body.Bytes()...),
			ExpiresAt:  time.Now().Add(ttl),
			Shared:     shared,
		})
	})
}

func (cc *CacheControl) hasCredentials(h http.Header) bool {
	if h.Get("Authorization") != "" || h.Get("Cookie") != "" {
		return true
	}
	for _, name := range cc.CredentialHeaders {
		if h.Get(name) != "" {
			return true
		}
	}
	return false
}

// isStorable reports whether a response may be kept in a shared cache.
func isStorable(status int, header http.Header, cc cacheControlDirectives) bool {
	switch status {
	case http.StatusOK, http.StatusNonAuthoritativeInfo, http.StatusNoContent,
		http.StatusMovedPermanently, http.StatusPermanentRedirect,
		http.StatusNotFound, http.StatusGone:
	default:
		return false
	}
	if cc.noStore || cc.noCache || cc.private || cc.sMaxAge == 0 || (cc.sMaxAge < 0 && cc.maxAge == 0) {
		return false
	}
	if len(header.Values("Set-Cookie")) > 0 {
		return false
	}
	// Accept-Encoding is part of the cache key; any other Vary is not.
	for _, line := range header.Values("Vary") {
		for _, name := range strings.Split(line, ",") {
			if name = strings.TrimSpace(name); name != "" && !strings.EqualFold(name, "Accept-Encoding") {
				return false
			}
		}
	}
	return true
}

func (cc *CacheControl) Close() error { return nil }

func writeCachedResponse(w http.ResponseWriter, cached *utils.CachedResponse) {
	for key, vals := range cached.Headers {
		for _, v := range vals {
			w.Header().Add(key, v)
		}
	}
	w.Header().Set("X-Cache", "HIT")
	w.WriteHeader(cached.StatusCode)
	_, _ = w.Write(cached.Body)
}

// captureResponseWriter buffers the response body up to max bytes so it can
// be cached. Once the limit is exceeded, buffering stops, the overflow flag
// is set, and the entry is skipped at the end of the chain. Bytes still
// stream through to the client unchanged.
type captureResponseWriter struct {
	http.ResponseWriter
	statusCode int
	body       *bytes.Buffer
	max        int
	overflow   bool
}

func (c *captureResponseWriter) WriteHeader(code int) {
	c.statusCode = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *captureResponseWriter) Write(b []byte) (int, error) {
	if !c.overflow {
		if c.body.Len()+len(b) > c.max {
			c.overflow = true
			c.body.Reset()
		} else {
			c.body.Write(b)
		}
	}
	return c.ResponseWriter.Write(b)
}

// Unwrap exposes the underlying ResponseWriter so http.ResponseController can
// reach Hijacker/Flusher/Pusher implementations on the original writer.
func (c *captureResponseWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

type cacheControlDirectives struct {
	noCache bool
	noStore bool
	private bool
	public  bool
	maxAge  int // seconds; -1 means not set
	sMaxAge int // seconds; -1 means not set
}

// parseCacheControl reads every Cache-Control line of h.
func parseCacheControl(h http.Header) cacheControlDirectives {
	d := cacheControlDirectives{maxAge: -1, sMaxAge: -1}
	for _, directive := range strings.Split(strings.Join(h.Values("Cache-Control"), ","), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(strings.ToLower(directive)), "=")
		switch name {
		case "no-cache":
			d.noCache = true
		case "no-store":
			d.noStore = true
		case "private":
			d.private = true
		case "public":
			d.public = true
		case "max-age":
			if v, err := strconv.Atoi(value); err == nil {
				d.maxAge = v
			}
		case "s-maxage":
			if v, err := strconv.Atoi(value); err == nil {
				d.sMaxAge = v
			}
		}
	}
	return d
}

func buildCacheKey(r *http.Request) [16]byte {
	bp := keyBufPool.Get().(*[]byte)
	buf := (*bp)[:0]
	buf = append(buf, r.Host...)
	buf = append(buf, '-')
	buf = append(buf, r.Method...)
	buf = append(buf, '-')
	buf = append(buf, r.URL.Path...)
	buf = append(buf, '?')
	buf = append(buf, r.URL.RawQuery...)
	for _, v := range r.Header.Values("Accept-Encoding") {
		buf = append(buf, '\n')
		buf = append(buf, v...)
	}
	sum := md5.Sum(buf)
	*bp = buf[:0]
	keyBufPool.Put(bp)
	return sum
}
