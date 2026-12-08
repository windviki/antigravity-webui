package main

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const testBase = "/proxy/3103"

// testBundle carries the two patch anchors in the shape of the official main
// bundle, under names that prove the patches do not depend on minification.
const testBundle = `var moa=/^(\/jetski-devs)?\/web\/[^/]+/;` +
	`function xk(){return typeof window==="undefined"?!1:!!window.__APP_CONFIG__?.isRemoteControl}` +
	`function $zk(){if(xk()&&typeof window!=="undefined"){let a=window.location.pathname.match(moa);return a?a[0]:void 0}}` +
	`function Ak(a){var b=$zk();return b&&a.startsWith("/")?b+a:a}` +
	`function $ye(){return window.location.origin};var v={baseUrl:$ye()};`

const (
	testBundlePatchedHelper = `function $zk(){if(typeof window!=="undefined"){let a=window.location.pathname.match(window.__AGY_BASE_PATH_RE__||moa);return a?a[0]:void 0}}`
	testBundlePatchedBase   = `function $ye(){return window.location.origin+(typeof $zk==="function"?$zk()||"":"")}`
)

const testHTML = `<!doctype html>
<html lang="en">
  <head>
<script>window.__APP_CONFIG__ = {"csrfToken":"abc"};</script>
    <link rel="preconnect" href="https://www.gstatic.com" />
    <link rel="stylesheet" href="/jetbox.css" />
    <link rel="icon" type="image/svg+xml" href="data:image/svg+xml,<svg><text>🎁</text></svg>" />
  </head>
  <body>
    <div id="root"></div>
    <script defer src="/prism_bundle.js"></script>
    <script src="/main.js"></script>
  </body>
</html>`

func mustContainAll(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
}

func mustNotContainAny(t *testing.T, body string, unwanted ...string) {
	t.Helper()
	for _, s := range unwanted {
		if strings.Contains(body, s) {
			t.Fatalf("unexpected %q in:\n%s", s, body)
		}
	}
}

func TestNormalizeBasePath(t *testing.T) {
	ok := map[string]string{
		"":                  "",
		"  ":                "",
		"/":                 "",
		testBase:            testBase,
		testBase + "/":      testBase,
		testBase + "//":     testBase,
		"  /a/b/c  ":        "/a/b/c",
		"/jetski-devs_1.~x": "/jetski-devs_1.~x",
	}
	for in, want := range ok {
		got, err := normalizeBasePath(in)
		if err != nil || got != want {
			t.Fatalf("normalizeBasePath(%q) = %q, %v; want %q, nil", in, got, err, want)
		}
	}
	for _, in := range []string{"proxy", "/proxy?x=1", "/proxy#f", "/a b", `/a"b`, "/a<b", "/代理"} {
		if got, err := normalizeBasePath(in); err == nil {
			t.Fatalf("normalizeBasePath(%q) = %q, nil; want an error", in, got)
		}
	}
}

func TestPatchWebUIBundle(t *testing.T) {
	patched := string(patchWebUIBundle([]byte(testBundle)))
	mustContainAll(t, patched, testBundlePatchedHelper, testBundlePatchedBase)
	mustNotContainAny(t, patched, `if(xk()&&typeof window`, `{return window.location.origin}`)

	// Applying the patch to its own output changes nothing.
	if again := string(patchWebUIBundle([]byte(patched))); again != patched {
		t.Fatalf("patch is not idempotent:\n%s", again)
	}

	// Secondary bundles and workers have neither anchor and must pass through.
	for _, js := range []string{"console.log('untouched');", "", `var a=1;function f(){return a}`} {
		if got := patchWebUIBundle([]byte(js)); string(got) != js {
			t.Fatalf("secondary bundle %q was modified: %q", js, got)
		}
	}

	// A main bundle whose helper is not recognised is left alone (and warned about).
	stubborn := `window.__APP_CONFIG__?.isRemoteControl;function $ye(){return window.location.origin};`
	if got := patchWebUIBundle([]byte(stubborn)); string(got) != stubborn {
		t.Fatalf("unrecognised main bundle was modified: %q", got)
	}

	// Two candidates for the RPC base helper: none is patched, the helper still is.
	ambiguous := strings.Replace(testBundle, `function $ye(){return window.location.origin};`,
		`function $ye(){return window.location.origin};function other(){return window.location.origin};`, 1)
	got := string(patchWebUIBundle([]byte(ambiguous)))
	mustContainAll(t, got, testBundlePatchedHelper)
	mustNotContainAny(t, got, testBundlePatchedBase)
}

func TestInjectMainWebUIHTMLBasePath(t *testing.T) {
	out := string(injectMainWebUIHTMLAt([]byte(testHTML), testBase))
	mustContainAll(t, out,
		`href="https://www.gstatic.com"`, // absolute stays absolute
		`href="/proxy/3103/jetbox.css"`,
		`src="/proxy/3103/prism_bundle.js"`,
		`src="/proxy/3103/main.js"`,
		`href="/proxy/3103/favicon.svg"`,
		`href="/proxy/3103/manifest.webmanifest"`,
		`var ROOT="/proxy/3103";`, // sidecar iframe shim follows the base
		`var P="/proxy/3103";`,    // runtime shim
		`window.__AGY_BASE_PATH_RE__=/^\/proxy\/3103(?=\/|$)/;`,
		`data-agy-base-path-shim`,
		`data-agy-sidecar-iframe-shim`,
	)
	mustNotContainAny(t, out, "🎁", `href="/jetbox.css"`, `src="/main.js"`, `"/proxy/3103/proxy/3103/"`)

	// The boot script must run before any inline script of the page.
	head := strings.Index(out, "<head>")
	boot := strings.Index(out, `window.__AGY_BASE_PATH_RE__=`)
	config := strings.Index(out, `window.__APP_CONFIG__ =`)
	if head < 0 || boot < head || boot > config {
		t.Fatalf("boot script (idx %d) must sit between <head> (idx %d) and the page scripts (idx %d):\n%s", boot, head, config, out)
	}

	// Without a base path nothing is prefixed and no boot script is injected.
	root := string(injectMainWebUIHTMLAt([]byte(testHTML), ""))
	mustContainAll(t, root, `href="/jetbox.css"`, `src="/main.js"`, `href="/favicon.svg"`, `var ROOT="";`)
	mustNotContainAny(t, root, "🎁", testBase, "__AGY_BASE_PATH_RE__", "data-agy-base-path-shim")

	// Base-path special characters are escaped inside the embedded regexp literal.
	escaped := string(injectMainWebUIHTMLAt([]byte(testHTML), "/a.b+c"))
	mustContainAll(t, escaped, `window.__AGY_BASE_PATH_RE__=/^\/a\.b\+c(?=\/|$)/;`, `var P="/a.b+c";`)
}

func TestRewriteCSSURLs(t *testing.T) {
	css := "a{background:url(/a.png)}b{src:url( \"/f.woff2\" ) format(\"woff2\")}" +
		"c{background:url('//cdn/x.png')}d{background:url(data:image/png;base64,AA)}e{background:url(/x/y/z.png?q=1)}"
	got := string(rewriteCSSURLs([]byte(css), testBase))
	want := "a{background:url(/proxy/3103/a.png)}b{src:url( \"/proxy/3103/f.woff2\" ) format(\"woff2\")}" +
		"c{background:url('//cdn/x.png')}d{background:url(data:image/png;base64,AA)}e{background:url(/proxy/3103/x/y/z.png?q=1)}"
	if got != want {
		t.Fatalf("css mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestBasePathHeadersAndURLs(t *testing.T) {
	if got := rewriteSetCookiePath("sid=1; Path=/; HttpOnly", testBase); got != "sid=1; Path=/proxy/3103/; HttpOnly" {
		t.Fatalf("cookie Path=/ mismatch: %s", got)
	}
	if got := rewriteSetCookiePath("sid=1; path=/agent; Secure", testBase); got != "sid=1; path=/proxy/3103/agent; Secure" {
		t.Fatalf("cookie Path=/agent mismatch: %s", got)
	}
	if got := rewriteSetCookiePath("sid=1; Path=/proxy/3103/x", testBase); got != "sid=1; Path=/proxy/3103/x" {
		t.Fatalf("cookie already under base was rewritten: %s", got)
	}
	if got := rewriteSetCookiePath("sid=1", testBase); got != "sid=1; Path=/proxy/3103/" {
		t.Fatalf("cookie without Path mismatch: %s", got)
	}

	for in, want := range map[string]string{
		"/agent/abc":                 "/proxy/3103/agent/abc",
		"/proxy/3103/agent/abc":      "/proxy/3103/agent/abc",
		"//other.example/x":          "//other.example/x",
		"https://other.example/x":    "https://other.example/x",
		"":                           "",
		"/proxy/31031/sibling-app/x": "/proxy/3103/proxy/31031/sibling-app/x",
	} {
		if got := prefixRootAbsoluteURL(in, testBase); got != want {
			t.Fatalf("prefixRootAbsoluteURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSidecarRewritersUnderBasePath(t *testing.T) {
	rawHTML := `<html><head><script src="/preload.js"></script><link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Inter"><link rel="stylesheet" href="/styles.css"></head><body><form action='/api/submit'></form></body></html>`
	rewritten := string(rewriteSidecarHTMLAt([]byte(rawHTML), 40805, testBase))
	mustContainAll(t, rewritten,
		`data-agy-sidecar-shim`,
		`var P="/proxy/3103/_sidecar_proxy/40805";`,
		`var PORT="40805";`,
		`src="/proxy/3103/_sidecar_proxy/40805/preload.js"`,
		`href="/proxy/3103/_sidecar_proxy/40805/styles.css"`,
		`action='/proxy/3103/_sidecar_proxy/40805/api/submit'`,
		`href="https://fonts.googleapis.com/css2?family=Inter"`,
	)
	// The shim has to be in place before the first rewired script loads.
	if strings.Index(rewritten, "data-agy-sidecar-shim") > strings.Index(rewritten, "/preload.js") {
		t.Fatalf("sidecar shim must precede preload.js:\n%s", rewritten)
	}

	if got := rewriteSidecarSetCookieAt("agy_sidecar_swarm_swarm_board=abc123; Path=/; HttpOnly", 40805, testBase); got != "agy_sidecar_swarm_swarm_board=abc123; Path=/proxy/3103/_sidecar_proxy/40805/; HttpOnly" {
		t.Fatalf("sidecar cookie mismatch: %s", got)
	}
	if got := rewriteSidecarLocationAt("/board?a=1", 40805, testBase); got != "/proxy/3103/_sidecar_proxy/40805/board?a=1" {
		t.Fatalf("sidecar location mismatch: %s", got)
	}
	if got := rewriteSidecarLocationAt("http://localhost:40805/board", 40805, testBase); got != "/proxy/3103/_sidecar_proxy/40805/board" {
		t.Fatalf("sidecar loopback location mismatch: %s", got)
	}
	if got := rewriteSidecarLocationAt("https://example.com/other", 40805, testBase); got != "https://example.com/other" {
		t.Fatalf("external location was modified: %s", got)
	}
}

func TestProxyBasePathEndToEnd(t *testing.T) {
	var servedGzip bool
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/agent/conv-123":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Reporting-Endpoints", `crash-reporting="/_crash_report?nonce=abc"`)
			_, _ = io.WriteString(w, testHTML)
		case "/main.js", "/page_agent_bundle.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Header().Set("Etag", `W/"v1"`)
			w.Header().Set("Set-Cookie", "sid=1; Path=/; HttpOnly")
			if r.Header.Get("If-None-Match") == `W/"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			body := "console.log('untouched');"
			if r.URL.Path == "/main.js" {
				body = testBundle
			}
			// Like language_server, compress for clients that accept it. The proxy
			// must still deliver the patched bundle as plain bytes.
			if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				servedGzip = true
				w.Header().Set("Content-Encoding", "gzip")
				gz := gzip.NewWriter(w)
				defer gz.Close()
				_, _ = gz.Write([]byte(body))
				return
			}
			_, _ = io.WriteString(w, body)
		case "/jetbox.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = io.WriteString(w, "a{background:url(/a.png)}")
		case "/redirect":
			http.Redirect(w, r, "/agent/abc", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	allow := func(context.Context, int) bool { return true }
	handler := buildProxyHandlerAt(target, "test-csrf", allow, testBase)
	proxySrv := httptest.NewServer(handler)
	defer proxySrv.Close()

	// get fetches a path through the proxy, optionally with a validator.
	get := func(path, ifNoneMatch string) (*http.Response, string) {
		t.Helper()
		r, err := http.NewRequest(http.MethodGet, proxySrv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ifNoneMatch != "" {
			r.Header.Set("If-None-Match", ifNoneMatch)
		}
		resp, err := proxySrv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(body)
	}

	// HTML SPA routes are fully relocated under the base path.
	for _, path := range []string{"/", "/agent/conv-123"} {
		resp, body := get(path, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d", path, resp.StatusCode)
		}
		mustContainAll(t, body, `src="/proxy/3103/main.js"`, `href="/proxy/3103/jetbox.css"`, "data-agy-base-path-shim")
		if got := resp.Header.Get("Reporting-Endpoints"); got != `crash-reporting="/proxy/3103/_crash_report?nonce=abc"` {
			t.Fatalf("Reporting-Endpoints=%q", got)
		}
		if got := resp.Header.Get("Set-Cookie"); got != "" {
			t.Fatalf("unexpected Set-Cookie on %s: %q", path, got)
		}
	}

	// The main bundle gets both base-path patches; plain bytes were requested.
	resp, body := get("/main.js", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /main.js status=%d", resp.StatusCode)
	}
	mustContainAll(t, body, testBundlePatchedHelper, testBundlePatchedBase)
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding=%q, want the patched bundle delivered as plain bytes", got)
	}
	if !servedGzip {
		t.Fatal("expected upstream to serve main.js gzip-compressed, so the decode-and-patch path is exercised")
	}
	if got := resp.Header.Get("Set-Cookie"); got != "sid=1; Path=/proxy/3103/; HttpOnly" {
		t.Fatalf("Set-Cookie=%q", got)
	}
	if got := resp.Header.Get("Etag"); got != `W/"v1"` {
		t.Fatalf("Etag=%q, want the upstream validator kept for revalidation", got)
	}

	// Conditional requests still revalidate against upstream.
	resp, _ = get("/main.js", `W/"v1"`)
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional GET /main.js status=%d, want 304", resp.StatusCode)
	}

	// Secondary scripts pass through untouched.
	_, body = get("/page_agent_bundle.js", "")
	if body != "console.log('untouched');" {
		t.Fatalf("secondary script was modified: %q", body)
	}

	_, body = get("/jetbox.css", "")
	if body != "a{background:url(/proxy/3103/a.png)}" {
		t.Fatalf("css not relocated: %q", body)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err = noRedirect.Get(proxySrv.URL + "/redirect")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := resp.Header.Get("Location"); got != "/proxy/3103/agent/abc" {
		t.Fatalf("redirect Location=%q", got)
	}

	// Sidecar entry redirects keep the base path; the icon manifest is relocated too.
	resp, err = noRedirect.Get(proxySrv.URL + "/_sidecar_proxy/40805?token=t")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := resp.Header.Get("Location"); got != "/proxy/3103/_sidecar_proxy/40805/?token=t" {
		t.Fatalf("sidecar redirect Location=%q", got)
	}
	_, body = get("/manifest.webmanifest", "")
	mustContainAll(t, body, `"start_url": "/proxy/3103/"`, `"src": "/proxy/3103/antigravity-logo.png"`)
}
