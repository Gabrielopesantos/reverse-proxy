package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func wafStatus(t *testing.T, config string, r *http.Request) (int, string) {
	t.Helper()
	mw, err := Build(TypeWAF, context.Background(), []byte(config))
	if err != nil {
		t.Fatal(err)
	}
	var body []byte
	w := httptest.NewRecorder()
	mw.Exec(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
	})).ServeHTTP(w, r)
	return w.Code, string(body)
}

func TestWAFForwardsWholeBody(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("abcdefghij"))
	r.Header.Set("Content-Type", "text/plain")
	if _, body := wafStatus(t, "max_body_bytes: 4", r); body != "abcdefghij" {
		t.Errorf("upstream body = %q", body)
	}
}

func TestWAFRules(t *testing.T) {
	request := func(target, header, value, form string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form))
		if form != "" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if header != "" {
			r.Header.Set(header, value)
		}
		return r
	}
	jsonRequest := func(body string) *http.Request {
		r := request("/x", "", "", body)
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	benign := []*http.Request{
		jsonRequest(`{"filter":"online=1","url":"/x?a=1&id=5"}`),
		request("/x", "User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko)", ""),
		request("/x", "User-Agent", "Mozilla/4.0 (compatible; MSIE 8.0; Windows NT 6.1)", ""),
		request("/x?a=1&id=5&sort=name", "", "", ""),
		request("/x?q=select+a+seat+from+the+list&online=1", "", "", ""),
		request("/x?q=JavaScript:+The+Good+Parts", "", "", ""),
		request("/x", "Cookie", "theme=dark; id=5; sh=1", ""),
		request("/x", "Referer", "https://example.com/?page=2&id=7", ""),
		request("/x", "", "", "name=O%27Brien&note=drop+me+a+line%3B+thanks"),
	}
	attacks := []*http.Request{
		jsonRequest(`{"q":"<svg/onload=alert(1)>"}`),
		request("/x", "", "", "q=%3Cscript%3E%zz"),
		request("/x", "Cookie", "a=%3Cscript%3E%", ""),
		request("/x", "", "", "q=%22onmouseover%3Dalert(1)"),
		request("/x", "", "", "q=1+AND+(select+password+from+users+limit+1)"),
		request("/x", "", "", "q=1;select+password+from+users+limit+1"),
		request("/x", "", "", "q=%3Bcat%24IFS/etc/passwd"),
		request("/x", "", "", "q=%3Bcat%24%7BIFS%7D/etc/passwd"),
		request("/x?q=%3Cscript%3Ealert(1)%3C/script%3E", "", "", ""),
		request("/x?q=%3Cimg+src%3Dx+onerror%3Dalert(1)%3E", "", "", ""),
		request("/x?q=1+UNION+SELECT+password", "", "", ""),
		request("/x?q=%27+OR+%271%27%3D%271", "", "", ""),
		request("/x?q=%3B+cat+/etc/passwd", "", "", ""),
		request("/x?q=%24(id)", "", "", ""),
		request("/x?f=%2e%2e%2fetc", "", "", ""),
		request("/x", "Cookie", "a=%3Cscript%3E", ""),
		request("/x", "", "", "q=%3Cscript%3E"),
	}
	for _, r := range benign {
		url, header := r.URL.String(), r.Header
		if code, _ := wafStatus(t, "{}", r); code != http.StatusOK {
			t.Errorf("benign %s %v: status %d", url, header, code)
		}
	}
	for _, r := range attacks {
		url, header := r.URL.String(), r.Header
		if code, _ := wafStatus(t, "{}", r); code != http.StatusForbidden {
			t.Errorf("attack %s %v: status %d", url, header, code)
		}
	}
}
