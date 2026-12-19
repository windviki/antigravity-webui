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

// atBase rewrites the root-absolute, double-quoted URLs this proxy itself embeds
// (icon links, web manifest) so they resolve under base; "" keeps them as is.
func atBase(s, base string) string {
	if base == "" {
		return s
	}
	return strings.ReplaceAll(s, `"/`, `"`+base+`/`)
}

func serveIconAsset(w http.ResponseWriter, r *http.Request, base string) bool {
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
			_, _ = io.WriteString(w, atBase(webManifestJSON, base))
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

// sidecarPrefixAt is the URL prefix a sidecar gateway is served under: the
// sidecar proxy prefix, itself nested under base when the WebUI is not served
// at the site root.
func sidecarPrefixAt(port int, base string) string {
	return fmt.Sprintf("%s%s%d", base, sidecarProxyPrefix, port)
}

var (
	headOpenTagRe       = regexp.MustCompile(`(?i)<head(?:\s[^>]*)?>`)
	sidecarRootAttrRe   = regexp.MustCompile(`(?i)(\b(?:src|href|action)\s*=\s*)(?:"(/[^"]*)"|'(/[^']*)')`)
	setCookiePathAttrRe = regexp.MustCompile(`(?i)(;\s*path=)([^;]*)`)
)

// ROOT is the base path the WebUI is served under ("" at the site root), so
// loopback sidecar gateways stay same-origin behind a reverse proxy sub-path.
const mainSidecarIframeShimTemplate = `<script data-agy-sidecar-iframe-shim>(function(){
  var ROOT=%q;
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
        return location.origin+ROOT+"/_sidecar_proxy/"+u.port+u.pathname+u.search+u.hash;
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

func mainSidecarIframeShimAt(base string) string {
	return fmt.Sprintf(mainSidecarIframeShimTemplate, base)
}

func buildSidecarRuntimeShim(port int) string {
	return buildRuntimeShim(sidecarPrefixAt(port, ""), strings.TrimSuffix(sidecarProxyPrefix, "/"), port, "data-agy-sidecar-shim")
}

// buildRuntimeShim returns a <script> that keeps every URL the embedded web app
// builds at runtime under prefix: fetch/XHR/EventSource/WebSocket/Worker calls,
// src/href/action assignments and inline HTML. Root-absolute and same-origin
// URLs get the prefix; relative, protocol-relative, other-origin and data/blob
// URLs are left alone, as are URLs already under prefix or sidecarRoot (the
// sidecar proxy prefix at its place in the URL space). For sidecar gateways
// (port > 0) absolute loopback URLs on that port are mapped to the same-origin
// prefix as well.
func buildRuntimeShim(prefix, sidecarRoot string, port int, attr string) string {
	return fmt.Sprintf(`<script %[4]s>(function(){
  var P=%[1]q;
  var SR=%[2]q;
  var PORT="%[3]d";
  function prefixed(p){return p===P||p.startsWith(P+"/");}
  function rw(u){
    if(typeof u!=="string"||!u)return u;
    if(prefixed(u))return u;
    if(u.charAt(0)==="#")return u;
    if(/^(?:data|blob|javascript|mailto|tel|about):/i.test(u))return u;
    if(u.charAt(0)==="/"&&u.charAt(1)!=="/")return P+u;
    try{
      var parsed=new URL(u,location.href);
      var pr=parsed.protocol;
      if(pr!=="http:"&&pr!=="https:"&&pr!=="ws:"&&pr!=="wss:")return u;
      var h=parsed.hostname.toLowerCase();
      if((h==="localhost"||h==="127.0.0.1"||h==="::1"||h==="[::1]")&&parsed.port===PORT&&!prefixed(parsed.pathname)){
        var outProto=(pr==="ws:"||pr==="wss:")?(location.protocol==="https:"?"wss:":"ws:"):location.protocol;
        return outProto+"//"+location.host+P+parsed.pathname+parsed.search+parsed.hash;
      }
      if(parsed.origin===location.origin&&!prefixed(parsed.pathname)){
        return parsed.origin+P+parsed.pathname+parsed.search+parsed.hash;
      }
      if((pr==="ws:"||pr==="wss:")&&parsed.host===location.host&&!prefixed(parsed.pathname)){
        var wsProto=pr==="wss:"?(location.protocol==="https:"?"wss:":"ws:"):pr;
        return wsProto+"//"+location.host+P+parsed.pathname+parsed.search+parsed.hash;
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
  function wrapWorker(Ctor){
    if(typeof Ctor!=="function")return;
    var Shim=function(url,options){return new Ctor(typeof url==="string"?rw(url):url,options);};
    Shim.prototype=Ctor.prototype;
    Shim.prototype.constructor=Shim;
    return Shim;
  }
  window.Worker=wrapWorker(window.Worker);
  window.SharedWorker=wrapWorker(window.SharedWorker);
  try{
    var push=history.pushState,replace=history.replaceState;
    function fix(u){
      if(typeof u!=="string"||u===""||u.charAt(0)!=="/"||u.charAt(1)==="/")return u;
      return prefixed(u)?u:P+u;
    }
    history.pushState=function(s,t,u){return push.call(history,s,t,u==null?u:fix(u))};
    history.replaceState=function(s,t,u){return replace.call(history,s,t,u==null?u:fix(u))};
  }catch(_){}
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
    function esc(s){return s.replace(/[.*+?^${}()|[\]\\\/]/g,"\\$&");}
    var htmlAttrRe=new RegExp("(<(?:img|script|link|audio|video|source|iframe)\\b[^>]*?\\s(?:src|href)\\s*=\\s*[\"'])/(?!(?:/)|(?:"+esc(P.slice(1))+"/)|(?:"+esc(SR.slice(1))+"/))","gi");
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
})();</script>`, prefix, sidecarRoot, port, attr)
}

func injectOfficialIconsHTML(html []byte) []byte {
	return injectOfficialIconsHTMLAt(html, "")
}

func injectOfficialIconsHTMLAt(html []byte, base string) []byte {
	links := []byte(atBase(officialIconLinks, base))
	if placeholderIconRe.Match(html) {
		return placeholderIconRe.ReplaceAll(html, links)
	}
	return insertBeforeFirst(html, []byte("</head>"), links)
}

func injectMainWebUIHTML(html []byte) []byte {
	return injectMainWebUIHTMLAt(html, "")
}

// injectMainWebUIHTMLAt prepares an HTML document of the main WebUI: official
// icons, then — when served under a base path — root-absolute src/href/action
// attributes and the boot shim that keeps runtime-built URLs under the base,
// plus the sidecar iframe shim before </head>.
func injectMainWebUIHTMLAt(html []byte, base string) []byte {
	return injectMainWebUIHTMLWith(html, base, "")
}

// injectMainWebUIHTMLWith is injectMainWebUIHTMLAt with one more script for
// the document's head (the shim of the CLI conversation mirror, if enabled).
func injectMainWebUIHTMLWith(html []byte, base string, extraHead string) []byte {
	out := injectOfficialIconsHTMLAt(html, base)
	if base != "" {
		out = prefixRootAbsoluteAttrs(out, base, nil)
	}
	if base != "" {
		out = insertAfterFirst(out, headOpenTagRe, []byte(basePathBootScript(base)))
	}
	if extraHead != "" {
		out = insertBeforeFirst(out, []byte("</head>"), []byte(extraHead))
	}
	return insertBeforeFirst(out, []byte("</head>"), []byte(mainSidecarIframeShimAt(base)))
}

// insertBeforeFirst inserts snippet before the first case-insensitive
// occurrence of tag, or returns doc unchanged when the tag is absent.
func insertBeforeFirst(doc, tag, snippet []byte) []byte {
	idx := bytes.Index(bytes.ToLower(doc), tag)
	if idx < 0 {
		return doc
	}
	out := make([]byte, 0, len(doc)+len(snippet)+2)
	out = append(out, doc[:idx]...)
	out = append(out, '\n')
	out = append(out, snippet...)
	out = append(out, '\n')
	out = append(out, doc[idx:]...)
	return out
}

// insertAfterFirst inserts snippet right after the first match of re, or
// returns doc unchanged when there is none.
func insertAfterFirst(doc []byte, re *regexp.Regexp, snippet []byte) []byte {
	loc := re.FindIndex(doc)
	if loc == nil {
		return doc
	}
	out := make([]byte, 0, len(doc)+len(snippet)+2)
	out = append(out, doc[:loc[1]]...)
	out = append(out, '\n')
	out = append(out, snippet...)
	out = append(out, '\n')
	out = append(out, doc[loc[1]:]...)
	return out
}

// prefixRootAbsoluteAttrs prefixes root-absolute src/href/action values (both
// quote styles) with prefix. Protocol-relative URLs, values already under
// prefix and those accepted by keep are left alone.
func prefixRootAbsoluteAttrs(html []byte, prefix string, keep func(string) bool) []byte {
	return sidecarRootAttrRe.ReplaceAllFunc(html, func(match []byte) []byte {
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
		if strings.HasPrefix(p, "//") || p == prefix || strings.HasPrefix(p, prefix+"/") || (keep != nil && keep(p)) {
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
}

func rewriteSidecarHTML(html []byte, port int) []byte {
	return rewriteSidecarHTMLAt(html, port, "")
}

func rewriteSidecarHTMLAt(html []byte, port int, base string) []byte {
	prefix := sidecarPrefixAt(port, base)
	// Paths already routed through the sidecar proxy (any port) are kept.
	rewritten := prefixRootAbsoluteAttrs(html, prefix, func(p string) bool {
		return strings.HasPrefix(p, base+sidecarProxyPrefix)
	})

	shim := buildRuntimeShim(prefix, strings.TrimSuffix(base+sidecarProxyPrefix, "/"), port, "data-agy-sidecar-shim")
	if loc := headOpenTagRe.FindIndex(rewritten); loc != nil {
		out := make([]byte, 0, len(rewritten)+len(shim)+4)
		out = append(out, rewritten[:loc[1]]...)
		out = append(out, '\n')
		out = append(out, shim...)
		out = append(out, '\n')
		out = append(out, rewritten[loc[1]:]...)
		return out
	}
	out := make([]byte, 0, len(rewritten)+len(shim)+2)
	out = append(out, shim...)
	out = append(out, '\n')
	out = append(out, rewritten...)
	return out
}

// rewriteSetCookiePath scopes a Set-Cookie header to the directory prefix
// (".../"), keeping a Path= that already lives under it.
func rewriteSetCookiePath(cookie, prefix string) string {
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

func rewriteSidecarSetCookie(cookie string, port int) string {
	return rewriteSidecarSetCookieAt(cookie, port, "")
}

func rewriteSidecarSetCookieAt(cookie string, port int, base string) string {
	return rewriteSetCookiePath(cookie, sidecarPrefixAt(port, base))
}

// prefixRootAbsoluteURL prefixes a root-absolute URL or path with base;
// absolute, protocol-relative and already-prefixed values are returned as is.
func prefixRootAbsoluteURL(v, base string) string {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") {
		return v
	}
	if trimmed == base || strings.HasPrefix(trimmed, base+"/") {
		return v
	}
	return base + trimmed
}

func rewriteSidecarLocation(location string, port int) string {
	return rewriteSidecarLocationAt(location, port, "")
}

func rewriteSidecarLocationAt(location string, port int, base string) string {
	prefix := sidecarPrefixAt(port, base)
	trimmed := strings.TrimSpace(location)
	if trimmed == "" {
		return location
	}
	if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") {
		return prefixRootAbsoluteURL(trimmed, prefix)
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

func (r *sidecarPortRegistry) openSubscribeStream(ctx context.Context, procedure string) (*http.Response, error) {
	endpoint := strings.TrimRight(r.target.String(), "/") + "/exa.language_server_pb.LanguageServerService/" + procedure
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
		resp, err := r.openSubscribeStream(ctx, "SubscribeToSidecars")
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
	resp, err := r.openSubscribeStream(reqCtx, "SubscribeToSidecars")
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

// ---------------------------------------------------------------------------
// Base path support (reverse proxy on a sub-path, e.g. code-server /proxy/<port>/)
// ---------------------------------------------------------------------------

// normalizeBasePath canonicalises --base-path: "" or "/" means the site root
// (no rewriting), otherwise "/some/prefix" without a trailing slash. Only URL
// path characters are accepted because the value is embedded in HTML and JS.
func normalizeBasePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || p == "/" {
		return "", nil
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("base path %q must start with /", raw)
	}
	p = strings.TrimRight(p, "/")
	for _, r := range p {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(`._~/-`, r)) {
			return "", fmt.Errorf("base path %q may only contain A-Z a-z 0-9 and . _ ~ / -", raw)
		}
	}
	return p, nil
}

// basePathBootScript defines the regexp the patched WebUI bundle uses to
// recognise the base path (see patchWebUIBundle) and loads the runtime shim.
func basePathBootScript(base string) string {
	var b strings.Builder
	b.WriteString(`<script>window.__AGY_BASE_PATH_RE__=/^`)
	for _, r := range base {
		if strings.ContainsRune(`\./*+?()|[]{}^$/`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteString(`(?=\/|$)/;</script>` + "\n")
	b.WriteString(buildRuntimeShim(base, strings.TrimSuffix(base+sidecarProxyPrefix, "/"), 0, "data-agy-base-path-shim"))
	return b.String()
}

// The official WebUI bundle derives every base-path-aware URL from one helper
// (router basepath, worker / icon / audio asset URLs, the initial route):
//
//	function zk(){if(xk()&&typeof window!=="undefined"){let a=window.location.pathname.match(moa);return a?a[0]:void 0}}
//
// xk() is only true in Google's hosted Remote Control deployment, whose prefix
// matches moa (/web/<x>), so under a self-chosen prefix the helper answers
// undefined. The patch lets it also match the prefix this proxy is served
// under; the regexp is defined by basePathBootScript. The RPC client takes its
// base URL from a second helper,
//
//	function $ye(){return window.location.origin}
//
// which gets the same prefix appended. Both anchors are matched structurally so
// minified renames survive, and a missing anchor is reported once, loudly.
var (
	basepathHelperRe = regexp.MustCompile(`function ([A-Za-z0-9_$]+)\(\)\{if\(([A-Za-z0-9_$]+)\(\)&&typeof window!=="undefined"\)\{let a=window\.location\.pathname\.match\(([A-Za-z0-9_$]+)\);return a\?a\[0\]:void 0\}\}`)
	lsBaseURLRe      = regexp.MustCompile(`function ([A-Za-z0-9_$]+)\(\)\{return window\.location\.origin\}`)
	// Found in the main bundle only; tells it apart from the smaller secondary
	// bundles and workers that legitimately contain neither anchor.
	mainBundleMarker = `window.__APP_CONFIG__?.isRemoteControl`

	bundleWarnings sync.Map
)

func warnBundleOnce(key, format string, args ...any) {
	if _, loaded := bundleWarnings.LoadOrStore(key, true); loaded {
		return
	}
	log.Printf("[antigravity-webui] WARN: "+format, args...)
}

// patchWebUIBundle applies the base-path patches to a JavaScript response.
func patchWebUIBundle(js []byte) []byte {
	return patchWebUIBundleWith(js, false)
}

// patchWebUIBundleWith is patchWebUIBundle plus, when cliConversations is set,
// the patch that lets the sidebar list the CLI's conversations.
func patchWebUIBundleWith(js []byte, cliConversations bool) []byte {
	s := string(js)
	if !strings.Contains(s, mainBundleMarker) {
		return js
	}
	out := patchBasePathHelpers(s)
	if cliConversations {
		out = string(patchCLISummariesVisible([]byte(out)))
	}
	return []byte(out)
}

// patchBasePathHelpers rewrites the WebUI bundle's two base-path helpers; see
// basepathHelperRe.
func patchBasePathHelpers(s string) string {
	if len(basepathHelperRe.FindAllString(s, -1)) != 1 {
		warnBundleOnce("basepath-helper", "the WebUI bundle's base-path helper was not recognised, so the router "+
			"does not know the base path and will most likely fail to render its routes; update basepathHelperRe "+
			"in this proxy for the current bundle")
		return s
	}
	out := basepathHelperRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := basepathHelperRe.FindStringSubmatch(match)
		return `function ` + sub[1] + `(){if(typeof window!=="undefined"){let a=window.location.pathname.match(window.__AGY_BASE_PATH_RE__||` +
			sub[3] + `);return a?a[0]:void 0}}`
	})
	helper := basepathHelperRe.FindStringSubmatch(s)[1]
	switch len(lsBaseURLRe.FindAllString(out, -1)) {
	case 1:
		out = lsBaseURLRe.ReplaceAllStringFunc(out, func(match string) string {
			name := lsBaseURLRe.FindStringSubmatch(match)[1]
			return `function ` + name + `(){return window.location.origin+(typeof ` + helper + `==="function"?` + helper + `()||"":"")}`
		})
	case 0:
		warnBundleOnce("ls-base-url", "the WebUI bundle's RPC base URL helper was not recognised; RPC calls rely on the "+
			"runtime shim alone; update lsBaseURLRe in this proxy for the current bundle")
	default:
		warnBundleOnce("ls-base-url", "found several candidates for the WebUI bundle's RPC base URL helper, none were "+
			"patched; RPC calls rely on the runtime shim alone; update lsBaseURLRe in this proxy for the current bundle")
	}
	return out
}

// cssURLRe matches the head of a root-absolute url() reference, quoted or not.
// The captured character after the slash excludes protocol-relative URLs
// (url(//host/x)) and the bare root url(/).
var cssURLRe = regexp.MustCompile(`(?i)(url\(\s*['"]?)/([^/'"])`)

// rewriteCSSURLs prefixes root-absolute url() references in a stylesheet.
func rewriteCSSURLs(css []byte, base string) []byte {
	return cssURLRe.ReplaceAll(css, []byte(`${1}`+base+`/${2}`))
}

// isTextAssetPath reports whether a request path names a script or stylesheet,
// i.e. a body the proxy rewrites when a base path is configured.
func isTextAssetPath(p string) bool {
	lastSeg := p[strings.LastIndex(p, "/")+1:]
	return strings.HasSuffix(lastSeg, ".js") || strings.HasSuffix(lastSeg, ".mjs") || strings.HasSuffix(lastSeg, ".css")
}

// reportingEndpointsPathRe matches a root-absolute endpoint value in a
// Reporting-Endpoints header (crash-reporting="/_crash_report?nonce=...").
var reportingEndpointsPathRe = regexp.MustCompile(`="(/[^"]*)"`)

// rewriteResponsePathHeaders keeps redirects, cookies and the crash-reporting
// endpoint of the main WebUI under base.
func rewriteResponsePathHeaders(resp *http.Response, base string) {
	if loc := resp.Header.Get("Location"); loc != "" {
		resp.Header.Set("Location", prefixRootAbsoluteURL(loc, base))
	}
	if cookies := resp.Header["Set-Cookie"]; len(cookies) > 0 {
		rewritten := make([]string, len(cookies))
		for i, c := range cookies {
			rewritten[i] = rewriteSetCookiePath(c, base)
		}
		resp.Header["Set-Cookie"] = rewritten
	}
	if re := resp.Header.Get("Reporting-Endpoints"); re != "" {
		resp.Header.Set("Reporting-Endpoints", reportingEndpointsPathRe.ReplaceAllString(re, `="`+base+`$1"`))
	}
}

// rewriteResponseBody replaces a buffered response body with the result of
// rewrite and fixes the declared length.
func rewriteResponseBody(resp *http.Response, rewrite func([]byte) []byte) error {
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	updated := rewrite(body)
	resp.Body = io.NopCloser(bytes.NewReader(updated))
	resp.ContentLength = int64(len(updated))
	resp.Header.Set("Content-Length", strconv.Itoa(len(updated)))
	return nil
}

func buildProxyHandler(target *url.URL, csrfToken string) http.Handler {
	return buildProxyHandlerAt(target, csrfToken, nil, "")
}

func buildProxyHandlerWithSidecars(target *url.URL, csrfToken string, sidecarAllowed sidecarAllowFunc) http.Handler {
	return buildProxyHandlerAt(target, csrfToken, sidecarAllowed, "")
}

// buildProxyHandlerAt serves the WebUI under base ("" = site root, no URL
// rewriting) and lets the same-origin sidecar proxy share that prefix.
func buildProxyHandlerAt(target *url.URL, csrfToken string, sidecarAllowed sidecarAllowFunc, base string) http.Handler {
	return buildProxyHandlerWithOptions(target, csrfToken, sidecarAllowed, proxyOptions{base: base})
}

// proxyOptions is what buildProxyHandler adds on top of the passthrough.
type proxyOptions struct {
	base             string // URL path prefix the WebUI is served under ("" = site root)
	cliConversations bool   // mirror the CLI's conversations: bundle patch, shim, endpoints
	uiLocale         string // non-empty: enable the WebUI's built-in i18n for this locale
	generation       string // identifies one run of language_server in the shim
	onActivity       func(input, draft bool)
}

// extraHead is the script to add to every WebUI document.
func (o proxyOptions) extraHead() string {
	var b strings.Builder
	if o.uiLocale != "" {
		// The official WebUI only loads its i18n catalogs when the
		// enable-i18n Mendel experiment is on. It can also be switched on by a
		// developer flag override; a launcher-level boot script is the
		// non-invasive equivalent of the app's developer mode + app_storage
		// override (the app package itself stays untouched).
		b.WriteString(`<script data-agy-ui-i18n-shim>(function(){` +
			`try{var k="jetski.developer.customFlagOverrides",o=null;` +
			`try{o=JSON.parse(window.localStorage.getItem(k)||"{}")}catch(e){}` +
			`if(!o||typeof o!=="object"||Array.isArray(o))o={};` +
			`if(o["enable-i18n"]!==true){o["enable-i18n"]=true;window.localStorage.setItem(k,JSON.stringify(o))}` +
			`}catch(e){}` +
			`if(window.__APP_CONFIG__){window.__APP_CONFIG__.devMode=true}` +
			`})();</script>`)
	}
	if o.cliConversations {
		b.WriteString(cliConversationsShim(o.generation))
	}
	return b.String()
}

func buildProxyHandlerWithOptions(target *url.URL, csrfToken string, sidecarAllowed sidecarAllowFunc, opt proxyOptions) http.Handler {
	base := opt.base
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
		} else if (base != "" || opt.cliConversations) && isTextAssetPath(req.URL.Path) {
			// Scripts and stylesheets are rewritten below, so they must arrive as
			// plain bytes; validators are kept so cached copies still revalidate.
			req.Header.Del("Accept-Encoding")
		}
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request != nil {
			if clientOrigin := resp.Request.Header.Get("X-Client-Origin-Internal"); clientOrigin != "" {
				if resp.Header.Get("Access-Control-Allow-Origin") != "" {
					resp.Header.Set("Access-Control-Allow-Origin", clientOrigin)
				}
			}
			if resp.Request.Method == http.MethodGet && resp.StatusCode == http.StatusOK {
				contentType := strings.ToLower(resp.Header.Get("Content-Type"))
				isScript := base != "" && strings.Contains(contentType, "javascript")
				if !isScript && opt.cliConversations && strings.Contains(contentType, "javascript") {
					isScript = true // the CLI patch needs the plain bytes as well
				}
				if resp.Header.Get("Content-Encoding") == "" {
					var err error
					switch {
					case strings.Contains(contentType, "text/html"):
						err = rewriteResponseBody(resp, func(body []byte) []byte {
							return injectMainWebUIHTMLWith(body, base, opt.extraHead())
						})
						resp.Header.Del("ETag")
					case isScript:
						err = rewriteResponseBody(resp, func(js []byte) []byte {
							return patchWebUIBundleWith(js, opt.cliConversations)
						})
					case base != "" && strings.Contains(contentType, "text/css"):
						err = rewriteResponseBody(resp, func(body []byte) []byte {
							return rewriteCSSURLs(body, base)
						})
					}
					if err != nil {
						return err
					}
				} else if isScript {
					warnBundleOnce("compressed-script", "upstream sent a compressed script, so the base-path patches were "+
						"not applied to it")
				}
			}
			if base != "" {
				rewriteResponsePathHeaders(resp, base)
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
			dest := sidecarPrefixAt(port, base) + "/"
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
		prefix := sidecarPrefixAt(port, base)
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
						rewritten[i] = rewriteSidecarSetCookieAt(c, port, base)
					}
					resp.Header["Set-Cookie"] = rewritten
				}
				if loc := resp.Header.Get("Location"); loc != "" {
					resp.Header.Set("Location", rewriteSidecarLocationAt(loc, port, base))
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
					updated := rewriteSidecarHTMLAt(body, port, base)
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
		if opt.cliConversations && serveProxyEndpoints(w, r, opt.generation, opt.onActivity) {
			return
		}
		if strings.HasPrefix(r.URL.Path, sidecarProxyPrefix) {
			serveSidecarProxy(w, r)
			return
		}
		if serveIconAsset(w, r, base) {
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

func envBoolOr(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return fallback
}

func envDurationOr(key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second // a plain number is seconds
		}
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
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

func servesWebUI(scheme string, port int) bool {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s://127.0.0.1:%d/", scheme, port), nil)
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

// webUIScheme reports how the WebUI is served on port: official language_server
// builds up to 2.41 listened with a self-signed HTTPS server, while 2.42 serves
// the same embedded WebUI over HTTP. Try HTTPS first so older builds keep their
// existing route, then fall back to HTTP.
func webUIScheme(port int) (string, bool) {
	for _, scheme := range []string{"https", "http"} {
		if servesWebUI(scheme, port) {
			return scheme, true
		}
	}
	return "", false
}

func waitForWebUIPort(ctx context.Context, pid int, lsDone <-chan error) (int, string, error) {
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return 0, "", ctx.Err()
		case err := <-lsDone:
			return 0, "", fmt.Errorf("language_server exited before becoming ready: %w", err)
		case <-deadline.C:
			return 0, "", errors.New("timed out waiting for language_server WebUI port")
		case <-ticker.C:
			for _, p := range listeningPortsForPID(pid) {
				if scheme, ok := webUIScheme(p); ok {
					return p, scheme, nil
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

// serveConfig is what every run of language_server has in common.
type serveConfig struct {
	lsBin, lsLogPath, shimDir, appDataDir, bind, password string
	uiLocale                                              string
	lsArgs                                                []string // command line without the CSRF token, which is new for every run
	port                                                  int
	base                                                  string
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
	port := flag.Int("port", envIntOr("PORT", 3103), "Local HTTP port to listen on")
	bind := flag.String("bind", envOr("HOST", "0.0.0.0"), "Bind address(es): IP, comma-separated list, or 'tailscale' (127.0.0.1 + Tailscale interface)")
	lsBin := flag.String("ls-bin", defaultLS, "Path to official Antigravity language_server binary")
	appDataDir := flag.String("app-data-dir", envOr("AGY_APP_DATA_DIR", "antigravity"), "Antigravity data directory under ~/.gemini (default: antigravity)")
	cliConversations := flag.Bool("cli-conversations", envBoolOr("AGY_CLI_CONVERSATIONS", false), "List and open the conversations of an installed Antigravity CLI in the WebUI, by mirroring them into the WebUI's data directory")
	cliSyncInterval := flag.Duration("cli-sync-interval", envDurationOr("AGY_CLI_SYNC_INTERVAL", 60*time.Second), "How often the CLI's conversations are mirrored (with --cli-conversations)")
	ideVersion := flag.String("ide-version", envOr("IDE_VERSION", ""), "IDE version reported to language_server")
	password := flag.String("password", envOr("AGY_WEBUI_PASSWORD", ""), "Optional HTTP Basic Auth password")
	basePath := flag.String("base-path", envOr("BASE_PATH", ""), "URL path prefix when served behind a reverse proxy on a sub-path (e.g. /proxy/3103); empty = site root")
	uiLocale := flag.String("ui-locale", envOr("AGY_UI_LOCALE", envOr("UI_LOCALE", "")), "UI locale passed to language_server (IETF BCP 47, e.g. zh-CN); empty = official default")
	flag.Parse()

	base, err := normalizeBasePath(*basePath)
	if err != nil {
		log.Fatalf("base-path: %v", err)
	}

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

	lsArgs := []string{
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
	}
	if l := strings.TrimSpace(*uiLocale); l != "" {
		lsArgs = append(lsArgs, "--locale", l)
	}
	cfg := serveConfig{
		lsBin: absLS, lsLogPath: filepath.Join(runtimeDir, "language_server.log"), shimDir: shimDir, appDataDir: *appDataDir,
		bind: *bind, password: *password, uiLocale: strings.TrimSpace(*uiLocale), lsArgs: lsArgs, port: *port, base: base,
	}

	var mirrorOpt *cliMirrorOptions
	if *cliConversations {
		opt, err := cliMirrorOptionsFor(*cliSyncInterval, *appDataDir, runtimeDir)
		if err != nil {
			log.Fatalf("cli-conversations: %v", err)
		}
		mirrorOpt = &opt
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	go watchOAuthURLFile(ctx, oauthURLFile)

	// language_server is normally run once.  With the CLI conversations mirrored
	// it is run again whenever the mirror replaced a copy the WebUI had loaded.
	// Pages tell one run from the next by generation, which must not repeat
	// while a page opened under an earlier proxy process can still be around.
	boot := time.Now().UnixNano()
	for run := 1; ; run++ {
		restart, err := serve(ctx, cfg, fmt.Sprintf("%d-%d", boot, run), mirrorOpt)
		if err != nil {
			log.Fatal(err)
		}
		if !restart {
			return
		}
		log.Printf("[cli-mirror] Restarting language_server so that the WebUI shows the CLI conversations the mirror updated")
	}
}

// serve runs language_server once and proxies to it until ctx is done, the
// child exits, the HTTP server fails, or the mirror asks for a restart.
func serve(ctx context.Context, cfg serveConfig, generation string, mirrorOpt *cliMirrorOptions) (restart bool, err error) {
	if mirrorOpt != nil {
		// Before language_server starts, so that a CLI conversation is there the
		// first time a page asks for one.  A mirror that cannot run must not take
		// the WebUI down with it: listing conversations that cannot be opened is
		// worse than not listing them, so this run goes ahead without them.
		report, err := runMirror(ctx, *mirrorOpt, nil)
		switch {
		case ctx.Err() != nil:
			return false, nil
		case err != nil:
			log.Printf("[cli-mirror] WARN: %v; the CLI's conversations are left out until this works", err)
			mirrorOpt = nil
		default:
			logMirrorReport(log.Default(), report)
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	csrfToken := newUUIDv4()
	cmd := exec.Command(cfg.lsBin, append(append([]string{}, cfg.lsArgs...), "--csrf_token", csrfToken)...)
	cmd.Dir = filepath.Dir(cfg.lsBin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "AGY_WEBUI_PASSWORD=") || strings.HasPrefix(kv, "HOST=") || strings.HasPrefix(kv, "PORT=") ||
			strings.HasPrefix(kv, "BASE_PATH=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "PATH="+cfg.shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Env = env

	logFile, logErr := os.OpenFile(cfg.lsLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if logErr == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		defer func() { _ = logFile.Close() }()
	}

	log.Printf("[antigravity-webui] Launching official language_server (v%s, app_data_dir=%s)...", readVersionFile(cfg.lsBin), cfg.appDataDir)
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("failed to start language_server: %w", err)
	}
	lsPID := cmd.Process.Pid

	var terminated bool
	terminateLS := func() {
		// Once is enough: after the child is reaped its process group id may be
		// handed to another process.
		if terminated || cmd.Process == nil {
			return
		}
		terminated = true
		_ = syscall.Kill(-lsPID, syscall.SIGTERM)
		time.Sleep(500 * time.Millisecond)
		_ = syscall.Kill(-lsPID, syscall.SIGKILL)
	}
	defer terminateLS()

	lsDone := make(chan error, 1)
	go func() {
		lsDone <- cmd.Wait()
	}()

	lsPort, lsScheme, err := waitForWebUIPort(runCtx, lsPID, lsDone)
	if err != nil {
		if ctx.Err() != nil { // asked to stop while still starting
			return false, nil
		}
		// log.Fatalf skips the deferred cleanup; without this the child would
		// outlive the proxy.
		terminateLS()
		return false, fmt.Errorf("language_server startup failed: %w (see %s)", err, cfg.lsLogPath)
	}

	target, err := url.Parse(fmt.Sprintf("%s://127.0.0.1:%d", lsScheme, lsPort))
	if err != nil {
		return false, fmt.Errorf("parse upstream url: %w", err)
	}

	sidecarReg := newSidecarPortRegistry(target, csrfToken)
	go sidecarReg.Start(runCtx)

	var mirror *cliMirror
	if mirrorOpt != nil {
		mirror = newCLIMirror(*mirrorOpt, sidecarReg, log.Default())
	}
	var onActivity func(input, draft bool)
	if mirror != nil {
		onActivity = mirror.noteActivity
	}
	handler := buildProxyHandlerWithOptions(target, csrfToken, sidecarReg.IsAllowed, proxyOptions{
		base:             cfg.base,
		cliConversations: mirror != nil,
		uiLocale:         cfg.uiLocale,
		generation:       generation,
		onActivity:       onActivity,
	})

	bindHosts := resolveBindHosts(cfg.bind, detectTailscaleIPv4s)
	srv := &http.Server{
		Handler:           basicAuthMiddleware(cfg.password, handler),
		ReadHeaderTimeout: 15 * time.Second,
	}

	listeners := make([]net.Listener, 0, len(bindHosts))
	listenURLs := make([]string, 0, len(bindHosts))
	portStr := strconv.Itoa(cfg.port)
	for _, h := range bindHosts {
		addr := net.JoinHostPort(h, portStr)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			for _, openLn := range listeners {
				_ = openLn.Close()
			}
			return false, fmt.Errorf("listen %s failed: %w", addr, err)
		}
		listeners = append(listeners, ln)
		listenURLs = append(listenURLs, "http://"+addr)
	}

	log.Printf("[antigravity-webui] Official WebUI ready (pure passthrough, zero patches)")
	log.Printf("[antigravity-webui] Upstream: %s (pid=%d)", target.String(), lsPID)
	log.Printf("[antigravity-webui] Listening on %s", strings.Join(listenURLs, ", "))
	if cfg.base != "" {
		log.Printf("[antigravity-webui] Base path: %s (open the WebUI at <proxy origin>%s/)", cfg.base, cfg.base)
	}
	if cfg.password != "" {
		log.Printf("[antigravity-webui] HTTP Basic Auth enabled")
	}

	srvErr := make(chan error, len(listeners))
	for _, ln := range listeners {
		l := ln
		go func() {
			srvErr <- srv.Serve(l)
		}()
	}

	restartRequested := make(chan struct{}, 1)
	if mirror != nil {
		go mirror.supervise(runCtx, restartRequested, time.Now())
	}

	exited := false
	select {
	case <-runCtx.Done():
		if ctx.Err() != nil {
			log.Printf("[antigravity-webui] Shutting down...")
		}
	case err := <-lsDone:
		exited = true
		log.Printf("[antigravity-webui] language_server exited unexpectedly: %v", err)
	case err := <-srvErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[antigravity-webui] HTTP server error: %v", err)
		}
	case <-restartRequested:
		restart = true
	}

	cancel() // stops the sidecar registry and the mirror's goroutines
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
	terminateLS()
	if !exited {
		select { // reap the child so the port and the log file are free for the next run
		case <-lsDone:
		case <-time.After(5 * time.Second):
		}
	}
	return restart, nil
}
