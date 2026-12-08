package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed assets/*
var embeddedAssets embed.FS

var placeholderIconRe = regexp.MustCompile(`(?is)<link\b(?:[^>"']|"[^"]*"|'[^']*')*\brel=["']icon["'](?:[^>"']|"[^"]*"|'[^']*')*/?>`)

const officialIconLinks = `<link rel="icon" type="image/svg+xml" href="/favicon.svg" sizes="any" />
    <link rel="icon" type="image/x-icon" href="/favicon.ico" sizes="48x48" />
    <link rel="icon" type="image/png" href="/antigravity-logo.png" sizes="276x276" />
    <link rel="apple-touch-icon" href="/apple-touch-icon.png" sizes="180x180" />
    <link rel="manifest" href="/manifest.webmanifest" />`

const webManifestJSON = `{
  "name": "Antigravity",
  "short_name": "Antigravity",
  "start_url": "/",
  "display": "standalone",
  "background_color": "#0b0d12",
  "theme_color": "#0b0d12",
  "icons": [
    { "src": "/antigravity-logo.png", "sizes": "276x276", "type": "image/png" },
    { "src": "/apple-touch-icon.png", "sizes": "180x180", "type": "image/png" },
    { "src": "/favicon.svg", "sizes": "any", "type": "image/svg+xml" }
  ]
}
`

func serveIconAsset(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	var assetPath, contentType string
	switch r.URL.Path {
	case "/favicon.svg":
		assetPath, contentType = "assets/favicon.svg", "image/svg+xml; charset=utf-8"
	case "/favicon.ico":
		assetPath, contentType = "assets/favicon.ico", "image/x-icon"
	case "/apple-touch-icon.png", "/apple-touch-icon-precomposed.png":
		assetPath, contentType = "assets/apple-touch-icon.png", "image/png"
	case "/antigravity-logo.png":
		assetPath, contentType = "assets/antigravity-logo.png", "image/png"
	case "/manifest.webmanifest":
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, webManifestJSON)
		}
		return true
	default:
		return false
	}

	data, err := embeddedAssets.ReadFile(assetPath)
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
	return true
}

const sidecarProxyPrefix = "/_sidecar_proxy/"

var (
	headOpenTagRe       = regexp.MustCompile(`(?i)<head(?:\s[^>]*)?>`)
	sidecarRootAttrRe   = regexp.MustCompile(`(?i)(\b(?:src|href|action)\s*=\s*)(?:"(/[^"]*)"|'(/[^']*)')`)
	setCookiePathAttrRe = regexp.MustCompile(`(?i)(;\s*path=)([^;]*)`)
)

const mainSidecarIframeShim = `<script data-agy-sidecar-iframe-shim>(function(){
  var host=(location.hostname||"").toLowerCase();
  function rewrite(el,val){
    if(typeof val!=="string"||!val)return val;
    if(el&&el.dataset&&el.dataset.testid==="browser-iframe")return val;
    try{
      var u=new URL(val,location.href);
      var h=u.hostname.toLowerCase();
      if((u.protocol==="http:"||u.protocol==="https:")&&
         (h==="localhost"||h==="127.0.0.1"||h==="::1"||h==="[::1]")&&
         u.port&&!(h===host&&u.port===location.port)&&
         !u.pathname.startsWith("/_sidecar_proxy/")){
        return location.origin+"/_sidecar_proxy/"+u.port+u.pathname+u.search+u.hash;
      }
    }catch(_){}
    return val;
  }
  var desc=Object.getOwnPropertyDescriptor(HTMLIFrameElement.prototype,"src");
  if(desc&&desc.set){
    Object.defineProperty(HTMLIFrameElement.prototype,"src",{
      configurable:true,
      enumerable:desc.enumerable,
      get:desc.get,
      set:function(v){return desc.set.call(this,rewrite(this,v));}
    });
  }
  var origSetAttr=Element.prototype.setAttribute;
  Element.prototype.setAttribute=function(name,value){
    if(this instanceof HTMLIFrameElement&&typeof name==="string"&&name.toLowerCase()==="src"){
      value=rewrite(this,value);
    }
    return origSetAttr.call(this,name,value);
  };
})();</script>`

func buildSidecarRuntimeShim(port int) string {
	prefix := fmt.Sprintf("%s%d", sidecarProxyPrefix, port)
	return fmt.Sprintf(`<script data-agy-sidecar-shim>(function(){
  var P=%q;
  var PORT=%q;
  function rw(u){
    if(typeof u!=="string"||!u)return u;
    if(u.startsWith(P+"/")||u===P)return u;
    if(u.charAt(0)==="#")return u;
    if(/^(?:data|blob|javascript|mailto|tel|about):/i.test(u))return u;
    if(u.charAt(0)==="/"&&u.charAt(1)!=="/")return P+u;
    try{
      var parsed=new URL(u,location.href);
      var pr=parsed.protocol;
      if(pr!=="http:"&&pr!=="https:"&&pr!=="ws:"&&pr!=="wss:")return u;
      var h=parsed.hostname.toLowerCase();
      if((h==="localhost"||h==="127.0.0.1"||h==="::1"||h==="[::1]")&&parsed.port===PORT&&!parsed.pathname.startsWith(P+"/")){
        var outProto=(pr==="ws:"||pr==="wss:")?(location.protocol==="https:"?"wss:":"ws:"):location.protocol;
        return outProto+"//"+location.host+P+parsed.pathname+parsed.search+parsed.hash;
      }
      if(parsed.origin===location.origin&&parsed.pathname.charAt(0)==="/"&&!parsed.pathname.startsWith(P+"/")){
        return parsed.origin+P+parsed.pathname+parsed.search+parsed.hash;
      }
    }catch(_){}
    return u;
  }
  var origFetch=window.fetch;
  if(origFetch){
    window.fetch=function(input,init){
      if(typeof input==="string"){
        input=rw(input);
      }else if(typeof URL!=="undefined"&&input instanceof URL){
        input=rw(input.href);
      }else if(typeof Request!=="undefined"&&input instanceof Request){
        var next=rw(input.url);
        if(next!==input.url)input=new Request(next,input);
      }
      return origFetch.call(this,input,init);
    };
  }
  if(typeof XMLHttpRequest!=="undefined"&&XMLHttpRequest.prototype&&XMLHttpRequest.prototype.open){
    var origOpen=XMLHttpRequest.prototype.open;
    XMLHttpRequest.prototype.open=function(method,url){
      var args=Array.prototype.slice.call(arguments);
      if(typeof url==="string")args[1]=rw(url);
      else if(typeof URL!=="undefined"&&url instanceof URL)args[1]=rw(url.href);
      return origOpen.apply(this,args);
    };
  }
  if(typeof window.EventSource==="function"){
    var OrigES=window.EventSource;
    window.EventSource=function(url,init){
      var next=typeof url==="string"?rw(url):(typeof URL!=="undefined"&&url instanceof URL?rw(url.href):url);
      return new OrigES(next,init);
    };
    window.EventSource.prototype=OrigES.prototype;
  }
  if(typeof window.WebSocket==="function"){
    var OrigWS=window.WebSocket;
    window.WebSocket=function(url,protocols){
      var next=typeof url==="string"?rw(url):(typeof URL!=="undefined"&&url instanceof URL?rw(url.href):url);
      if(typeof next==="string"&&next.charAt(0)==="/"){
        next=(location.protocol==="https:"?"wss://":"ws://")+location.host+next;
      }
      return protocols!==undefined?new OrigWS(next,protocols):new OrigWS(next);
    };
    window.WebSocket.prototype=OrigWS.prototype;
    window.WebSocket.CONNECTING=OrigWS.CONNECTING;
    window.WebSocket.OPEN=OrigWS.OPEN;
    window.WebSocket.CLOSING=OrigWS.CLOSING;
    window.WebSocket.CLOSED=OrigWS.CLOSED;
  }
  function hookProp(Ctor,prop){
    if(typeof Ctor==="undefined"||!Ctor.prototype)return;
    var d=Object.getOwnPropertyDescriptor(Ctor.prototype,prop);
    if(!d||!d.set)return;
    Object.defineProperty(Ctor.prototype,prop,{
      configurable:true,
      enumerable:d.enumerable,
      get:d.get,
      set:function(v){return d.set.call(this,typeof v==="string"?rw(v):v);}
    });
  }
  hookProp(typeof HTMLImageElement!=="undefined"?HTMLImageElement:undefined,"src");
  hookProp(typeof HTMLScriptElement!=="undefined"?HTMLScriptElement:undefined,"src");
  hookProp(typeof HTMLLinkElement!=="undefined"?HTMLLinkElement:undefined,"href");
  hookProp(typeof HTMLMediaElement!=="undefined"?HTMLMediaElement:undefined,"src");
  hookProp(typeof HTMLSourceElement!=="undefined"?HTMLSourceElement:undefined,"src");
  hookProp(typeof HTMLIFrameElement!=="undefined"?HTMLIFrameElement:undefined,"src");
  hookProp(typeof HTMLFormElement!=="undefined"?HTMLFormElement:undefined,"action");
  var origSetAttr=Element.prototype.setAttribute;
  Element.prototype.setAttribute=function(name,value){
    if(typeof name==="string"&&typeof value==="string"){
      var lower=name.toLowerCase();
      if(lower==="src"||lower==="href"||lower==="action")value=rw(value);
    }
    return origSetAttr.call(this,name,value);
  };
  var ihDesc=Object.getOwnPropertyDescriptor(Element.prototype,"innerHTML");
  if(ihDesc&&ihDesc.set){
    var htmlAttrRe=/(<(?:img|script|link|audio|video|source|iframe)\b[^>]*?\s(?:src|href)\s*=\s*["'])\/(?!\/|_sidecar_proxy\/)/gi;
    Object.defineProperty(Element.prototype,"innerHTML",{
      configurable:true,
      enumerable:ihDesc.enumerable,
      get:ihDesc.get,
      set:function(v){
        if(typeof v==="string"&&v.indexOf("/")!==-1)v=v.replace(htmlAttrRe,"$1"+P+"/");
        return ihDesc.set.call(this,v);
      }
    });
  }
})();</script>`, prefix, strconv.Itoa(port))
}

func injectOfficialIconsHTML(html []byte) []byte {
	if placeholderIconRe.Match(html) {
		return placeholderIconRe.ReplaceAll(html, []byte(officialIconLinks))
	}
	lower := bytes.ToLower(html)
	if idx := bytes.Index(lower, []byte("</head>")); idx >= 0 {
		out := make([]byte, 0, len(html)+len(officialIconLinks)+8)
		out = append(out, html[:idx]...)
		out = append(out, '\n')
		out = append(out, []byte(officialIconLinks)...)
		out = append(out, '\n')
		out = append(out, html[idx:]...)
		return out
	}
	return html
}

func injectMainWebUIHTML(html []byte) []byte {
	out := injectOfficialIconsHTML(html)
	lower := bytes.ToLower(out)
	if idx := bytes.Index(lower, []byte("</head>")); idx >= 0 {
		res := make([]byte, 0, len(out)+len(mainSidecarIframeShim)+4)
		res = append(res, out[:idx]...)
		res = append(res, '\n')
		res = append(res, []byte(mainSidecarIframeShim)...)
		res = append(res, '\n')
		res = append(res, out[idx:]...)
		return res
	}
	return out
}

func rewriteSidecarHTML(html []byte, port int) []byte {
	prefix := fmt.Sprintf("%s%d", sidecarProxyPrefix, port)
	rewritten := sidecarRootAttrRe.ReplaceAllFunc(html, func(match []byte) []byte {
		sub := sidecarRootAttrRe.FindSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		attrPrefix := sub[1]
		quote := byte('"')
		pathBytes := sub[2]
		if len(pathBytes) == 0 {
			quote = '\''
			pathBytes = sub[3]
		}
		p := string(pathBytes)
		if strings.HasPrefix(p, "//") || strings.HasPrefix(p, sidecarProxyPrefix) {
			return match
		}
		var buf bytes.Buffer
		buf.Write(attrPrefix)
		buf.WriteByte(quote)
		buf.WriteString(prefix)
		buf.WriteString(p)
		buf.WriteByte(quote)
		return buf.Bytes()
	})

	shim := buildSidecarRuntimeShim(port)
	if loc := headOpenTagRe.FindIndex(rewritten); loc != nil {
		out := make([]byte, 0, len(rewritten)+len(shim)+4)
		out = append(out, rewritten[:loc[1]]...)
		out = append(out, '\n')
		out = append(out, []byte(shim)...)
		out = append(out, '\n')
		out = append(out, rewritten[loc[1]:]...)
		return out
	}
	out := make([]byte, 0, len(rewritten)+len(shim)+2)
	out = append(out, []byte(shim)...)
	out = append(out, '\n')
	out = append(out, rewritten...)
	return out
}

func rewriteSidecarSetCookie(cookie string, port int) string {
	prefix := fmt.Sprintf("%s%d", sidecarProxyPrefix, port)
	if loc := setCookiePathAttrRe.FindStringSubmatchIndex(cookie); loc != nil {
		pathVal := strings.TrimSpace(cookie[loc[4]:loc[5]])
		newPath := prefix + "/"
		if strings.HasPrefix(pathVal, prefix+"/") || pathVal == prefix {
			newPath = pathVal
		} else if strings.HasPrefix(pathVal, "/") && pathVal != "/" {
			newPath = prefix + pathVal
		}
		return cookie[:loc[4]] + newPath + cookie[loc[5]:]
	}
	return cookie + "; Path=" + prefix + "/"
}

func rewriteSidecarLocation(location string, port int) string {
	prefix := fmt.Sprintf("%s%d", sidecarProxyPrefix, port)
	trimmed := strings.TrimSpace(location)
	if trimmed == "" {
		return location
	}
	if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") {
		if strings.HasPrefix(trimmed, prefix+"/") || trimmed == prefix {
			return trimmed
		}
		return prefix + trimmed
	}
	if u, err := url.Parse(trimmed); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		h := strings.ToLower(u.Hostname())
		if (h == "localhost" || h == "127.0.0.1" || h == "::1") && u.Port() == strconv.Itoa(port) {
			p := u.EscapedPath()
			if p == "" {
				p = "/"
			}
			if !strings.HasPrefix(p, prefix+"/") && p != prefix {
				p = prefix + p
			}
			if u.RawQuery != "" {
				p += "?" + u.RawQuery
			}
			if u.Fragment != "" {
				p += "#" + u.Fragment
			}
			return p
		}
	}
	return location
}

func extractLoopbackPort(rawURL string) (int, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return 0, false
	}
	h := strings.ToLower(u.Hostname())
	if h != "localhost" && h != "127.0.0.1" && h != "::1" {
		return 0, false
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

func parseSidecarProxyPath(rawPath string) (port int, restPath string, needsSlashRedirect bool, ok bool) {
	if !strings.HasPrefix(rawPath, sidecarProxyPrefix) {
		return 0, "", false, false
	}
	tail := strings.TrimPrefix(rawPath, sidecarProxyPrefix)
	if tail == "" {
		return 0, "", false, false
	}
	portStr := tail
	rest := ""
	if idx := strings.IndexByte(tail, '/'); idx >= 0 {
		portStr = tail[:idx]
		rest = tail[idx:]
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return 0, "", false, false
	}
	if rest == "" {
		return p, "/", true, true
	}
	return p, rest, false, true
}

type sidecarAllowFunc func(ctx context.Context, port int) bool

type sidecarPortRegistry struct {
	target    *url.URL
	csrfToken string
	client    *http.Client

	mu          sync.RWMutex
	ports       map[int]struct{}
	lastRefresh time.Time
}

func newSidecarPortRegistry(target *url.URL, csrfToken string) *sidecarPortRegistry {
	return &sidecarPortRegistry{
		target:    target,
		csrfToken: csrfToken,
		client: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
				ForceAttemptHTTP2: false,
			},
		},
		ports: make(map[int]struct{}),
	}
}

func (r *sidecarPortRegistry) updateFromPayload(payload []byte) {
	var msg struct {
		Sidecars []struct {
			BaseURL string `json:"baseUrl"`
		} `json:"sidecars"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		return
	}
	next := make(map[int]struct{}, len(msg.Sidecars))
	for _, sc := range msg.Sidecars {
		if port, ok := extractLoopbackPort(sc.BaseURL); ok {
			next[port] = struct{}{}
		}
	}
	r.mu.Lock()
	r.ports = next
	r.lastRefresh = time.Now()
	r.mu.Unlock()
}

func (r *sidecarPortRegistry) openSubscribeStream(ctx context.Context) (*http.Response, error) {
	endpoint := strings.TrimRight(r.target.String(), "/") + "/exa.language_server_pb.LanguageServerService/SubscribeToSidecars"
	// Connect streaming envelope: 1-byte flags (0 = uncompressed) + 4-byte big-endian length + "{}"
	var env [7]byte
	env[0] = 0
	binary.BigEndian.PutUint32(env[1:5], 2)
	env[5] = '{'
	env[6] = '}'
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(env[:]))
	if err != nil {
		return nil, err
	}
	req.Host = r.target.Host
	req.Header.Set("Origin", r.target.String())
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("x-codeium-csrf-token", r.csrfToken)
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("SubscribeToSidecars returned HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func readConnectFrame(rd io.Reader) (flags byte, payload []byte, err error) {
	var hdr [5]byte
	if _, err = io.ReadFull(rd, hdr[:]); err != nil {
		return 0, nil, err
	}
	flags = hdr[0]
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > 8*1024*1024 {
		return 0, nil, fmt.Errorf("connect frame too large: %d", length)
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(rd, payload); err != nil {
		return 0, nil, err
	}
	return flags, payload, nil
}

func (r *sidecarPortRegistry) Start(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		resp, err := r.openSubscribeStream(ctx)
		if err == nil {
			for {
				flags, payload, frameErr := readConnectFrame(resp.Body)
				if frameErr != nil {
					break
				}
				// flags == 0: uncompressed JSON message; flags & 0x02: end-of-stream trailer
				if flags == 0 {
					r.updateFromPayload(payload)
				}
				if flags&0x02 != 0 {
					break
				}
			}
			_ = resp.Body.Close()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (r *sidecarPortRegistry) refreshOnce(ctx context.Context) {
	r.mu.RLock()
	recent := time.Since(r.lastRefresh) < 500*time.Millisecond
	r.mu.RUnlock()
	if recent {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	resp, err := r.openSubscribeStream(reqCtx)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if flags, payload, err := readConnectFrame(resp.Body); err == nil && flags == 0 {
		r.updateFromPayload(payload)
	}
}

func (r *sidecarPortRegistry) IsAllowed(ctx context.Context, port int) bool {
	r.mu.RLock()
	_, ok := r.ports[port]
	r.mu.RUnlock()
	if ok {
		return true
	}
	r.refreshOnce(ctx)
	r.mu.RLock()
	_, ok = r.ports[port]
	r.mu.RUnlock()
	return ok
}

func isPotentialHTMLRoute(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	p := r.URL.Path
	if p == "/" || p == "/index.html" {
		return true
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html") {
		return true
	}
	// SPA routes typically have no file extension in the last path segment.
	lastSeg := p[strings.LastIndex(p, "/")+1:]
	return lastSeg != "" && !strings.Contains(lastSeg, ".")
}

func buildProxyHandler(target *url.URL, csrfToken string) http.Handler {
	return buildProxyHandlerWithSidecars(target, csrfToken, nil)
}

func buildProxyHandlerWithSidecars(target *url.URL, csrfToken string, sidecarAllowed sidecarAllowFunc) http.Handler {
	// Pure reverse proxy: HTTP/1.1 + WebSocket passthrough + zero-buffer streaming.
	// Replaces the 🎁 placeholder favicon tag and injects a minimal same-origin iframe
	// shim in HTML SPA documents so UI sidecars (e.g. Swarm) also work over remote/Tailscale access.
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	proxy.Transport = &http.Transport{
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}

	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		clientOrigin := strings.TrimSpace(req.Header.Get("Origin"))
		maybeHTML := isPotentialHTMLRoute(req)
		origDirector(req)
		req.Host = target.Host
		req.Header.Set("Origin", target.String())
		req.Header.Set("x-codeium-csrf-token", csrfToken)
		if clientOrigin != "" {
			req.Header.Set("X-Client-Origin-Internal", clientOrigin)
		} else {
			req.Header.Del("X-Client-Origin-Internal")
		}
		if maybeHTML {
			req.Header.Del("Accept-Encoding")
			req.Header.Del("If-None-Match")
			req.Header.Del("If-Modified-Since")
		}
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request != nil {
			if clientOrigin := resp.Request.Header.Get("X-Client-Origin-Internal"); clientOrigin != "" {
				if resp.Header.Get("Access-Control-Allow-Origin") != "" {
					resp.Header.Set("Access-Control-Allow-Origin", clientOrigin)
				}
			}
			if resp.Request.Method == http.MethodGet &&
				resp.StatusCode == http.StatusOK &&
				strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") &&
				resp.Header.Get("Content-Encoding") == "" {
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					return err
				}
				updated := injectMainWebUIHTML(body)
				resp.Body = io.NopCloser(bytes.NewReader(updated))
				resp.ContentLength = int64(len(updated))
				resp.Header.Set("Content-Length", strconv.Itoa(len(updated)))
				resp.Header.Del("ETag")
			}
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, proxyErr error) {
		if errors.Is(proxyErr, context.Canceled) {
			return
		}
		log.Printf("[proxy] %s %s -> %v", r.Method, r.URL.Path, proxyErr)
		http.Error(w, "Upstream language_server unavailable", http.StatusBadGateway)
	}

	sidecarTransport := &http.Transport{
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}

	serveSidecarProxy := func(w http.ResponseWriter, r *http.Request) {
		port, restPath, needsRedirect, ok := parseSidecarProxyPath(r.URL.Path)
		if !ok {
			http.Error(w, "Invalid sidecar proxy path", http.StatusBadRequest)
			return
		}
		if sidecarAllowed == nil || !sidecarAllowed(r.Context(), port) {
			http.Error(w, "Sidecar port not authorized", http.StatusForbidden)
			return
		}
		if needsRedirect {
			dest := fmt.Sprintf("%s%d/", sidecarProxyPrefix, port)
			if r.URL.RawQuery != "" {
				dest += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, dest, http.StatusTemporaryRedirect)
			return
		}

		upstreamURL := &url.URL{
			Scheme: "http",
			Host:   fmt.Sprintf("127.0.0.1:%d", port),
		}
		prefix := fmt.Sprintf("%s%d", sidecarProxyPrefix, port)
		sp := &httputil.ReverseProxy{
			FlushInterval: -1,
			Transport:     sidecarTransport,
			Director: func(req *http.Request) {
				req.URL.Scheme = upstreamURL.Scheme
				req.URL.Host = upstreamURL.Host
				req.URL.Path = restPath
				req.URL.RawPath = ""
				req.Host = fmt.Sprintf("localhost:%d", port)
				if req.Header.Get("Origin") != "" {
					req.Header.Set("Origin", fmt.Sprintf("http://localhost:%d", port))
				}
				if ref := req.Header.Get("Referer"); ref != "" {
					if ru, err := url.Parse(ref); err == nil && strings.HasPrefix(ru.Path, prefix) {
						sub := strings.TrimPrefix(ru.Path, prefix)
						if sub == "" {
							sub = "/"
						}
						ru.Scheme = "http"
						ru.Host = fmt.Sprintf("localhost:%d", port)
						ru.Path = sub
						req.Header.Set("Referer", ru.String())
					}
				}
				req.Header.Del("Accept-Encoding")
				req.Header.Del("If-None-Match")
				req.Header.Del("If-Modified-Since")
			},
			ModifyResponse: func(resp *http.Response) error {
				if cookies := resp.Header["Set-Cookie"]; len(cookies) > 0 {
					rewritten := make([]string, len(cookies))
					for i, c := range cookies {
						rewritten[i] = rewriteSidecarSetCookie(c, port)
					}
					resp.Header["Set-Cookie"] = rewritten
				}
				if loc := resp.Header.Get("Location"); loc != "" {
					resp.Header.Set("Location", rewriteSidecarLocation(loc, port))
				}
				if resp.Request != nil &&
					resp.Request.Method == http.MethodGet &&
					strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") &&
					resp.Header.Get("Content-Encoding") == "" {
					body, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if err != nil {
						return err
					}
					updated := rewriteSidecarHTML(body, port)
					resp.Body = io.NopCloser(bytes.NewReader(updated))
					resp.ContentLength = int64(len(updated))
					resp.Header.Set("Content-Length", strconv.Itoa(len(updated)))
					resp.Header.Del("ETag")
				}
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, proxyErr error) {
				if errors.Is(proxyErr, context.Canceled) {
					return
				}
				log.Printf("[sidecar-proxy:%d] %s %s -> %v", port, r.Method, restPath, proxyErr)
				http.Error(w, "Upstream sidecar unavailable", http.StatusBadGateway)
			},
		}
		sp.ServeHTTP(w, r)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, sidecarProxyPrefix) {
			serveSidecarProxy(w, r)
			return
		}
		if serveIconAsset(w, r) {
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

const (
	defaultAPIServerURL      = "https://generativelanguage.googleapis.com"
	defaultCloudCodeEndpoint = "https://daily-cloudcode-pa.googleapis.com"
)

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envIntOr(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 65535 {
			return n
		}
	}
	return fallback
}

func newUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("csrf-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func readVersionFile(lsBin string) string {
	verFile := filepath.Join(filepath.Dir(lsBin), "version.txt")
	if data, err := os.ReadFile(verFile); err == nil {
		if v := strings.TrimSpace(string(data)); v != "" {
			return v
		}
	}
	return "2.37.0"
}

func writeBrowserShim(shimDir, urlFile string) error {
	if err := os.MkdirAll(shimDir, 0o700); err != nil {
		return err
	}
	_ = os.WriteFile(urlFile, nil, 0o600)

	quoted := "'" + strings.ReplaceAll(urlFile, "'", `'\''`) + "'"
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    http://*|https://*)\n" +
		"      printf '%s\\n' \"$arg\" >> " + quoted + "\n" +
		"      exit 0\n" +
		"      ;;\n" +
		"  esac\n" +
		"done\n"
	return os.WriteFile(filepath.Join(shimDir, "xdg-open"), []byte(script), 0o755)
}

func watchOAuthURLFile(ctx context.Context, urlFile string) {
	seen := 0
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			data, err := os.ReadFile(urlFile)
			if err != nil || len(data) == 0 {
				continue
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			for i := seen; i < len(lines); i++ {
				u := strings.TrimSpace(lines[i])
				if u != "" {
					log.Printf("\n================ Google OAuth 登录链接 ================\n%s\n========================================================", u)
				}
			}
			seen = len(lines)
		}
	}
}

// listeningPortsForPID inspects /proc/<pid>/fd and /proc/net/tcp{,6} (Linux stdlib only).
func listeningPortsForPID(pid int) []int {
	inodes := map[string]struct{}{}
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		link, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if err != nil {
			continue
		}
		if strings.HasPrefix(link, "socket:[") && strings.HasSuffix(link, "]") {
			inode := link[len("socket:[") : len(link)-1]
			inodes[inode] = struct{}{}
		}
	}
	if len(inodes) == 0 {
		return nil
	}

	portSet := map[int]struct{}{}
	for _, procNet := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(procNet)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		// Skip header line
		sc.Scan()
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 10 {
				continue
			}
			// 0A == TCP_LISTEN
			if fields[3] != "0A" {
				continue
			}
			if _, ok := inodes[fields[9]]; !ok {
				continue
			}
			addrParts := strings.Split(fields[1], ":")
			if len(addrParts) != 2 {
				continue
			}
			p, err := strconv.ParseInt(addrParts[1], 16, 32)
			if err == nil && p > 0 && p <= 65535 {
				portSet[int(p)] = struct{}{}
			}
		}
		_ = f.Close()
	}

	ports := make([]int, 0, len(portSet))
	for p := range portSet {
		ports = append(ports, p)
	}
	sort.Ints(ports)
	return ports
}

var probeClient = &http.Client{
	Timeout: 2 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		ForceAttemptHTTP2: false,
	},
}

func servesWebUI(port int) bool {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://127.0.0.1:%d/", port), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "text/html")
	resp, err := probeClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return false
	}
	return strings.Contains(string(head), "__APP_CONFIG__")
}

func waitForWebUIPort(ctx context.Context, pid int, lsDone <-chan error) (int, error) {
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case err := <-lsDone:
			return 0, fmt.Errorf("language_server exited before becoming ready: %w", err)
		case <-deadline.C:
			return 0, errors.New("timed out waiting for language_server WebUI port")
		case <-ticker.C:
			for _, p := range listeningPortsForPID(pid) {
				if servesWebUI(p) {
					return p, nil
				}
			}
		}
	}
}

func basicAuthMiddleware(password string, next http.Handler) http.Handler {
	if password == "" {
		return next
	}
	expected := []byte(password)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pass, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(pass), expected) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Antigravity WebUI"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isTailscaleIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	// Tailscale assigns addresses from the CGNAT range 100.64.0.0/10.
	return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

func detectTailscaleIPv4s() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var preferred, fallback []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		name := strings.ToLower(iface.Name)
		isTSName := strings.HasPrefix(name, "tailscale") || strings.HasPrefix(name, "ts")
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if !isTailscaleIPv4(ip) {
				continue
			}
			s := ip.To4().String()
			if isTSName {
				preferred = append(preferred, s)
			} else {
				fallback = append(fallback, s)
			}
		}
	}
	chosen := preferred
	if len(chosen) == 0 {
		chosen = fallback
	}
	sort.Strings(chosen)
	return dedupeStrings(chosen)
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func resolveBindHosts(spec string, detectTS func() []string) []string {
	var hosts []string
	for _, raw := range strings.Split(spec, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		switch strings.ToLower(tok) {
		case "local", "loopback":
			hosts = append(hosts, "127.0.0.1")
		case "tailscale":
			hosts = append(hosts, "127.0.0.1")
			var tsIPs []string
			if detectTS != nil {
				tsIPs = detectTS()
			}
			if len(tsIPs) == 0 {
				log.Printf("[antigravity-webui] Warning: bind=tailscale requested but no Tailscale IPv4 interface was found; listening on 127.0.0.1 only")
			} else {
				hosts = append(hosts, tsIPs...)
			}
		default:
			hosts = append(hosts, tok)
		}
	}
	hosts = dedupeStrings(hosts)
	if len(hosts) == 0 {
		return []string{"0.0.0.0"}
	}
	return hosts
}

func main() {
	exePath, _ := os.Executable()
	baseDir := filepath.Dir(exePath)
	if wd, err := os.Getwd(); err == nil {
		if _, err := os.Stat(filepath.Join(wd, "bin", "language_server")); err == nil {
			baseDir = wd
		}
	}

	defaultLS := envOr("LS_BIN", filepath.Join(baseDir, "bin", "language_server"))
	port := flag.Int("port", envIntOr("PORT", 20307), "Local HTTP port to listen on")
	bind := flag.String("bind", envOr("HOST", "0.0.0.0"), "Bind address(es): IP, comma-separated list, or 'tailscale' (127.0.0.1 + Tailscale interface)")
	lsBin := flag.String("ls-bin", defaultLS, "Path to official Antigravity language_server binary")
	appDataDir := flag.String("app-data-dir", envOr("AGY_APP_DATA_DIR", "antigravity"), "Antigravity data directory under ~/.gemini (default: antigravity)")
	ideVersion := flag.String("ide-version", envOr("IDE_VERSION", ""), "IDE version reported to language_server")
	password := flag.String("password", envOr("AGY_WEBUI_PASSWORD", ""), "Optional HTTP Basic Auth password")
	flag.Parse()

	absLS, err := filepath.Abs(*lsBin)
	if err != nil {
		log.Fatalf("resolve ls-bin: %v", err)
	}
	if _, err := os.Stat(absLS); err != nil {
		log.Fatalf("language_server not found at %s (run ./scripts/update-ls.sh first)", absLS)
	}

	ver := strings.TrimSpace(*ideVersion)
	if ver == "" {
		ver = readVersionFile(absLS)
	}

	runtimeDir := filepath.Join(filepath.Dir(filepath.Dir(absLS)), ".runtime")
	shimDir := filepath.Join(runtimeDir, "shim")
	oauthURLFile := filepath.Join(runtimeDir, "oauth-url.txt")
	if err := writeBrowserShim(shimDir, oauthURLFile); err != nil {
		log.Fatalf("create browser shim: %v", err)
	}

	csrfToken := newUUIDv4()
	args := []string{
		"--standalone",
		"--override_ide_name", "antigravity",
		"--subclient_type", "hub",
		"--override_ide_version", ver,
		"--override_user_agent_name", "antigravity",
		"--https_server_port", "0",
		"--app_data_dir", *appDataDir,
		"--api_server_url", envOr("AGY_API_SERVER_URL", defaultAPIServerURL),
		"--cloud_code_endpoint", envOr("AGY_CLOUD_CODE_ENDPOINT", defaultCloudCodeEndpoint),
		"--enable_sidecars",
		"--disable_telemetry",
		"--csrf_token", csrfToken,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	cmd := exec.Command(absLS, args...)
	cmd.Dir = filepath.Dir(absLS)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "AGY_WEBUI_PASSWORD=") || strings.HasPrefix(kv, "HOST=") || strings.HasPrefix(kv, "PORT=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Env = env

	lsLogPath := filepath.Join(runtimeDir, "language_server.log")
	if logFile, err := os.OpenFile(lsLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		defer logFile.Close()
	}

	log.Printf("[antigravity-webui] Launching official language_server (v%s, app_data_dir=%s)...", ver, *appDataDir)
	if err := cmd.Start(); err != nil {
		log.Fatalf("failed to start language_server: %v", err)
	}
	lsPID := cmd.Process.Pid

	terminateLS := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-lsPID, syscall.SIGTERM)
			time.Sleep(500 * time.Millisecond)
			_ = syscall.Kill(-lsPID, syscall.SIGKILL)
		}
	}
	defer terminateLS()

	lsDone := make(chan error, 1)
	go func() {
		lsDone <- cmd.Wait()
	}()

	go watchOAuthURLFile(ctx, oauthURLFile)

	lsPort, err := waitForWebUIPort(ctx, lsPID, lsDone)
	if err != nil {
		// log.Fatalf skips the deferred cleanup; without this the child would
		// outlive the proxy.
		terminateLS()
		log.Fatalf("language_server startup failed: %v (see %s)", err, lsLogPath)
	}

	target, err := url.Parse(fmt.Sprintf("https://127.0.0.1:%d", lsPort))
	if err != nil {
		terminateLS()
		log.Fatalf("parse upstream url: %v", err)
	}

	sidecarReg := newSidecarPortRegistry(target, csrfToken)
	go sidecarReg.Start(ctx)

	handler := buildProxyHandlerWithSidecars(target, csrfToken, sidecarReg.IsAllowed)

	bindHosts := resolveBindHosts(*bind, detectTailscaleIPv4s)
	srv := &http.Server{
		Handler:           basicAuthMiddleware(*password, handler),
		ReadHeaderTimeout: 15 * time.Second,
	}

	listeners := make([]net.Listener, 0, len(bindHosts))
	listenURLs := make([]string, 0, len(bindHosts))
	portStr := strconv.Itoa(*port)
	for _, h := range bindHosts {
		addr := net.JoinHostPort(h, portStr)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			for _, openLn := range listeners {
				_ = openLn.Close()
			}
			terminateLS()
			log.Fatalf("listen %s failed: %v", addr, err)
		}
		listeners = append(listeners, ln)
		listenURLs = append(listenURLs, "http://"+addr)
	}

	log.Printf("[antigravity-webui] Official WebUI ready (pure passthrough, zero patches)")
	log.Printf("[antigravity-webui] Upstream: %s (pid=%d)", target.String(), lsPID)
	log.Printf("[antigravity-webui] Listening on %s", strings.Join(listenURLs, ", "))
	if *password != "" {
		log.Printf("[antigravity-webui] HTTP Basic Auth enabled")
	}

	srvErr := make(chan error, len(listeners))
	for _, ln := range listeners {
		l := ln
		go func() {
			srvErr <- srv.Serve(l)
		}()
	}

	select {
	case <-ctx.Done():
		log.Printf("[antigravity-webui] Shutting down...")
	case err := <-lsDone:
		log.Printf("[antigravity-webui] language_server exited unexpectedly: %v", err)
	case err := <-srvErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[antigravity-webui] HTTP server error: %v", err)
		}
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
}
