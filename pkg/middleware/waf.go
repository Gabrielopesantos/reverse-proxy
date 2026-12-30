package middleware

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

func init() {
	RegisterYAML(TypeWAF, PhaseGuard, func() *WAFMiddleware { return &WAFMiddleware{} })
}

const defaultMaxBodyBytes = 65536

type WAFMode string

const (
	WAFModeBlock WAFMode = "block"
	WAFModeLog   WAFMode = "log"
)

// WAFMiddleware implements a Web Application Firewall middleware that inspects
// requests for common attack patterns.
type WAFMiddleware struct {
	Mode         WAFMode  `yaml:"mode"`           // "block" (default) | "log"
	Rules        []string `yaml:"rules"`          // which built-in rule sets to enable; empty = all
	MaxBodyBytes int64    `yaml:"max_body_bytes"` // max bytes of body to inspect; default 65536

	compiled []*compiledRule
	logger   *slog.Logger
}

type compiledRule struct {
	name string
	re   *regexp.Regexp
}

// eventHandlers lists common event attributes. Outside a tag, any other word
// that starts with "on" (such as "online=") is normal text.
const eventHandlers = `on(abort|animation\w+|auxclick|before\w+|blur|canplay\w*|change|click|contextmenu|copy|cut|` +
	`dblclick|drag\w*|drop|ended|error|focus\w*|hashchange|input|invalid|key\w+|load\w*|message|mouse\w+|` +
	`page\w+|paste|play\w*|pointer\w+|popstate|reset|resize|scroll\w*|search|select\w*|submit|toggle|` +
	`touch\w+|transition\w+|unload|wheel)`

// The rules match attack shapes, not single words or separators, so that normal
// traffic passes. A regex WAF is best effort.
var builtinRuleSets = map[string]string{
	"sql_injection": `(?i)` + strings.Join([]string{
		`\bunion(\s|/\*.*?\*/)+((all|distinct)(\s|/\*.*?\*/)+)?select\b`,
		`\bselect\s+(\*|[\w.]+(\s*,\s*[\w.]+)+|\w+\([^)]*\))\s*\bfrom\b`,
		`\bselect\s+[\w.]+\s+from\s+[\w.]+\s*(\b(where|limit|union|order\s+by|group\s+by)\b|;|--|\))`,
		`\(\s*select\s+[\w.]+\s+from\b`,
		`\binsert\s+into\s+[\w.]+\s*(\(|values\b)`,
		`\bdelete\s+from\s+[\w.]+\s*(\bwhere\b|;|--)`,
		`\bupdate\s+[\w.]+\s+set\s+[\w.]+\s*=`,
		`\bdrop\s+(table|database|schema)\s+[\w.]+\s*(;|--|$)`,
		`;\s*(delete\s+from|drop\s+table|insert\s+into|update\s+\w+\s+set)\b`,
		`'\s*(or|and)\s+('?\w*'?\s*(=|like\b)|\d)`,
		`\b(or|and)\s+\d+\s*=\s*\d+`,
		`('|;)\s*--`,
		`\b(sleep|pg_sleep|benchmark)\s*\(\s*\d`,
		`\bxp_cmdshell\b`,
	}, "|"),
	"xss": `(?i)<\s*(script|iframe|object|embed)\b|\b(javascript|vbscript):\S|\bdata\s*:\s*text/html|` +
		`<[a-z][^>]*[\s/"']on[a-z]{3,}\s*=|["']\s*` + eventHandlers + `\s*=`,
	"path_traversal": `(?i)(\.\.[\\/]|%2e%2e[\\/\%]|\.\.%2f|%2e%2e%2f)`,
	"command_injection": "([;|&`]|\\$\\()\\s*(/(usr/)?bin/)?" +
		"(cat|ls|id|whoami|uname|wget|curl|nc|bash|sh|rm|chmod|chown|python[23]?|perl|ping|sleep|echo|kill)" +
		"(\\s*($|[;|&`)<>])|[${]|\\s+[-/.$'\"\\w~])",
}

func (w *WAFMiddleware) Init(ctx context.Context) error {
	w.logger = LoggerFromContext(ctx)

	if w.MaxBodyBytes == 0 {
		w.MaxBodyBytes = defaultMaxBodyBytes
	}

	if w.Mode == "" {
		w.Mode = WAFModeBlock
	}

	names := w.Rules
	if len(names) == 0 {
		for name := range builtinRuleSets {
			names = append(names, name)
		}
	}

	for _, name := range names {
		pat, ok := builtinRuleSets[name]
		if !ok {
			return fmt.Errorf("waf: unknown rule %q", name)
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return err
		}
		w.compiled = append(w.compiled, &compiledRule{name: name, re: re})
	}
	return nil
}

func (w *WAFMiddleware) Exec(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if matched, rule, field := w.scan(r); matched {
			w.logger.Warn("suspicious request", "rule", rule, "field", field, "path", r.URL.Path, "ip", clientIP(r))
			if w.Mode == WAFModeBlock {
				http.Error(rw, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(rw, r)
	})
}

func (w *WAFMiddleware) Close() error { return nil }

func (w *WAFMiddleware) scan(r *http.Request) (matched bool, ruleName, field string) {
	// 1. URL: the decoded path and query values, then the raw form for encoded
	// traversal sequences.
	if rule := w.matchAny(r.URL.Path); rule != "" {
		return true, rule, "url"
	}
	if rule := w.matchQuery(r.URL.RawQuery); rule != "" {
		return true, rule, "url"
	}
	if rule := w.matchRawTraversal(r.URL.EscapedPath() + "?" + r.URL.RawQuery); rule != "" {
		return true, rule, "url"
	}

	// 2. Selected headers
	if rule := w.matchAny(r.Header.Get("User-Agent")); rule != "" {
		return true, rule, "User-Agent"
	}
	if rule := w.matchReferer(r.Header.Get("Referer")); rule != "" {
		return true, rule, "Referer"
	}
	for _, line := range r.Header.Values("Cookie") {
		for _, pair := range strings.Split(line, ";") {
			_, value, _ := strings.Cut(strings.TrimSpace(pair), "=")
			if rule := w.matchAny(unescape(value, false)); rule != "" {
				return true, rule, "Cookie"
			}
		}
	}

	// 3. Request body (only for text-like content types)
	ct := r.Header.Get("Content-Type")
	if r.Body != nil && isInspectableContentType(ct) {
		body, err := io.ReadAll(io.LimitReader(r.Body, w.MaxBodyBytes))
		// Put the inspected bytes back in front of the unread rest, so the
		// upstream receives the whole body.
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		if err == nil {
			var rule string
			if strings.Contains(strings.ToLower(ct), "application/x-www-form-urlencoded") {
				rule = w.matchQuery(string(body))
			} else {
				rule = w.matchAny(string(body))
			}
			if rule != "" {
				return true, rule, "body"
			}
		}
	}

	return false, "", ""
}

// matchQuery checks each decoded key and value of a URL-encoded string on its
// own, so that the "&" between parameters is not read as a shell operator.
func (w *WAFMiddleware) matchQuery(query string) string {
	for _, pair := range strings.Split(query, "&") {
		key, value, _ := strings.Cut(pair, "=")
		for _, s := range []string{key, value} {
			if rule := w.matchAny(unescape(s, true)); rule != "" {
				return rule
			}
		}
	}
	return ""
}

func (w *WAFMiddleware) matchReferer(referer string) string {
	base, query, _ := strings.Cut(referer, "?")
	if rule := w.matchAny(unescape(base, false)); rule != "" {
		return rule
	}
	return w.matchQuery(query)
}

func (w *WAFMiddleware) matchRawTraversal(s string) string {
	for _, cr := range w.compiled {
		if cr.name == "path_traversal" && cr.re.MatchString(s) {
			return cr.name
		}
	}
	return ""
}

// unescape decodes every valid %XX sequence in s and keeps invalid ones as they
// are, so that one bad escape does not hide the rest from the rules. plusIsSpace
// selects query decoding.
func unescape(s string, plusIsSpace bool) string {
	if !strings.ContainsAny(s, "%+") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '%' && i+2 < len(s):
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				out = append(out, byte(v))
				i += 2
				continue
			}
			out = append(out, s[i])
		case s[i] == '+' && plusIsSpace:
			out = append(out, ' ')
		default:
			out = append(out, s[i])
		}
	}
	return string(out)
}

func (w *WAFMiddleware) matchAny(s string) string {
	for _, cr := range w.compiled {
		if cr.re.MatchString(s) {
			return cr.name
		}
	}
	return ""
}

func isInspectableContentType(ct string) bool {
	ct = strings.ToLower(ct)
	return strings.Contains(ct, "application/x-www-form-urlencoded") ||
		strings.Contains(ct, "application/json") ||
		strings.Contains(ct, "text/")
}
