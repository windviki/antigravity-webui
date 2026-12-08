package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The Go tests above can check that the runtime shims are generated, but not
// what their JavaScript does. This harness executes the generated scripts in
// Node against a minimal fake DOM and asserts the URL rewriting the WebUI
// relies on under a base path. It is skipped when node is not installed.
const shimHarness = `"use strict";
const fs = require("fs"), vm = require("vm"), path = require("path");
const dir = process.argv[2], mode = process.argv[3];
const read = (f) => fs.readFileSync(path.join(dir, f), "utf8");
function scriptSource(html, attr) {
  const m = html.match(new RegExp("<script " + attr + ">([\\s\\S]*?)</script>"));
  if (!m) throw new Error("script not found: " + attr);
  return m[1];
}

const ORIGIN = "https://webui.example.com";
const P = "/proxy/3103";
const o = (p) => ORIGIN + p;

// ---- fake browser globals -------------------------------------------------
class Element {
  constructor() { this.attrs = {}; this._html = ""; this.dataset = {}; }
  setAttribute(n, v) { this.attrs[n] = v; }
  get innerHTML() { return this._html; }
  set innerHTML(v) { this._html = v; }
}
class HTMLElement extends Element {}
function withProps(Base, props) {
  const C = class extends Base {};
  for (const p of props) {
    Object.defineProperty(C.prototype, p, {
      configurable: true, enumerable: true,
      get() { return this["_" + p]; },
      set(v) { this["_" + p] = v; },
    });
  }
  return C;
}
const classes = {
  Element, HTMLElement,
  HTMLImageElement: withProps(HTMLElement, ["src"]),
  HTMLScriptElement: withProps(HTMLElement, ["src"]),
  HTMLLinkElement: withProps(HTMLElement, ["href"]),
  HTMLMediaElement: withProps(HTMLElement, ["src"]),
  HTMLSourceElement: withProps(HTMLElement, ["src"]),
  HTMLIFrameElement: withProps(HTMLElement, ["src"]),
  HTMLFormElement: withProps(HTMLElement, ["action"]),
};
const historyCalls = [];
const location = {
  origin: ORIGIN, host: "webui.example.com", hostname: "webui.example.com", protocol: "https:",
  href: o(P + "/agent/conv-1"), pathname: P + "/agent/conv-1", search: "", hash: "",
};
const made = { ws: [], worker: [], sharedWorker: [], es: [], xhr: [] };
class FakeWebSocket { constructor(url) { made.ws.push(url); this.url = url; } }
FakeWebSocket.CONNECTING = 0; FakeWebSocket.OPEN = 1; FakeWebSocket.CLOSING = 2; FakeWebSocket.CLOSED = 3;
class FakeWorker { constructor(url) { made.worker.push(url); this.url = url; } }
class FakeSharedWorker { constructor(url) { made.sharedWorker.push(url); this.url = url; } }
class FakeEventSource { constructor(url) { made.es.push(url); this.url = url; } }
class FakeXHR { open(method, url) { made.xhr.push(url); } }
Object.assign(globalThis, classes, {
  window: globalThis, location,
  history: { pushState(...a) { historyCalls.push(a); }, replaceState(...a) { historyCalls.push(a); } },
  fetch: (input) => ({ url: typeof input === "string" ? input : input.url }),
  WebSocket: FakeWebSocket, Worker: FakeWorker, SharedWorker: FakeSharedWorker,
  EventSource: FakeEventSource, XMLHttpRequest: FakeXHR,
});

// ---- checks ---------------------------------------------------------------
let failures = 0;
function check(label, got, want) {
  const ok = got === want;
  if (!ok) {
    failures++;
    console.log("FAIL " + label + "\n       got:  " + got + "\n       want: " + want);
  }
}
function finish() {
  console.log(failures ? failures + " shim check(s) FAILED" : "all shim checks passed");
  process.exit(failures ? 1 : 0);
}

if (mode === "sidecar") {
  vm.runInThisContext(scriptSource(read("sidecar.html"), "data-agy-sidecar-shim"));
  const SC = P + "/_sidecar_proxy/40805";
  check("sidecar fetch loopback absolute", fetch("http://localhost:40805/api").url, "https://webui.example.com" + SC + "/api");
  check("sidecar fetch root-absolute", fetch("/api").url, SC + "/api");
  check("sidecar fetch already proxied", fetch(o(SC + "/api")).url, o(SC + "/api"));
  check("sidecar fetch other loopback port", fetch("http://127.0.0.1:9999/x").url, "http://127.0.0.1:9999/x");
  check("sidecar websocket loopback", new WebSocket("ws://127.0.0.1:40805/ws").url, "wss://webui.example.com" + SC + "/ws");
  check("sidecar shared worker loopback", new SharedWorker("http://127.0.0.1:40805/shared.js").url, "https://webui.example.com" + SC + "/shared.js");
  const s = new HTMLElement();
  s.innerHTML = '<script src="/app.js"></script><img src="' + SC + '/a.png"><img src="' + P + '/_sidecar_proxy/999/b.png"><img src="//cdn/d.png">';
  check("sidecar innerHTML", s.innerHTML,
    '<script src="' + SC + '/app.js"></script><img src="' + SC + '/a.png"><img src="' + P + '/_sidecar_proxy/999/b.png"><img src="//cdn/d.png">');
  finish();
}

const html = read("index.html");
const boot = html.match(/<script>(window\.__AGY_BASE_PATH_RE__=[^<]*)<\/script>/);
if (!boot) throw new Error("boot script not found");
vm.runInThisContext(boot[1]);
vm.runInThisContext(scriptSource(html, "data-agy-base-path-shim"));
vm.runInThisContext(scriptSource(html, "data-agy-sidecar-iframe-shim"));

check("fetch root-absolute RPC", fetch("/exa.language_server_pb.LanguageServerService/GetFoo").url, P + "/exa.language_server_pb.LanguageServerService/GetFoo");
check("fetch same-origin absolute", fetch(o("/artifact?uri=x")).url, o(P + "/artifact?uri=x"));
check("fetch already prefixed", fetch(o(P + "/main.js")).url, o(P + "/main.js"));
check("fetch exact base path", fetch(P).url, P);
check("fetch Request object", fetch(new Request(o("/api/x"))).url, o(P + "/api/x"));
check("fetch URL object", fetch(new URL(o("/api/y"))).url, o(P + "/api/y"));
check("fetch other origin", fetch("https://other.example/x").url, "https://other.example/x");
check("fetch protocol-relative", fetch("//cdn.example/x").url, "//cdn.example/x");
check("fetch relative", fetch("sibling.js").url, "sibling.js");
check("fetch fragment", fetch("#top").url, "#top");
check("fetch data URL", fetch("data:text/plain,hi").url, "data:text/plain,hi");
check("fetch blob URL", fetch("blob:" + ORIGIN + "/uuid").url, "blob:" + ORIGIN + "/uuid");
check("fetch sibling app on same origin", fetch("/proxy/31031/x").url, P + "/proxy/31031/x");
check("fetch sibling app by absolute URL", fetch(o("/proxy/31031/x")).url, o(P + "/proxy/31031/x"));
check("websocket absolute same host", new WebSocket("wss://webui.example.com/voice/ws?id=1").url, "wss://webui.example.com" + P + "/voice/ws?id=1");
check("websocket root-absolute", new WebSocket("/exa.language_server_pb.LanguageServerService/Stream").url, "wss://webui.example.com" + P + "/exa.language_server_pb.LanguageServerService/Stream");
check("websocket already prefixed", new WebSocket("wss://webui.example.com" + P + "/ws").url, "wss://webui.example.com" + P + "/ws");
check("websocket other host", new WebSocket("wss://other.example/ws").url, "wss://other.example/ws");
check("websocket loopback port is not a sidecar here", new WebSocket("ws://127.0.0.1:45693/ws").url, "ws://127.0.0.1:45693/ws");
check("websocket with subprotocol", new WebSocket("/ws", ["proto"]).url, "wss://webui.example.com" + P + "/ws");

new Worker("/workers/pdf.worker.mjs");
new Worker("blob:" + ORIGIN + "/w");
new Worker(P + "/workers/shiki_worker.js?v=1");
check("worker root-absolute", made.worker[0], P + "/workers/pdf.worker.mjs");
check("worker blob", made.worker[1], "blob:" + ORIGIN + "/w");
check("worker already prefixed", made.worker[2], P + "/workers/shiki_worker.js?v=1");
check("worker instanceof", new Worker("/w.js") instanceof Worker, true);

new EventSource("/events");
new EventSource(o("/stream"));
check("eventsource root-absolute", made.es[0], P + "/events");
check("eventsource same-origin absolute", made.es[1], o(P + "/stream"));
const x = new XMLHttpRequest(); x.open("GET", "/xhr");
const y = new XMLHttpRequest(); y.open("POST", o("/xhr2"));
check("xhr root-absolute", made.xhr[0], P + "/xhr");
check("xhr same-origin absolute", made.xhr[1], o(P + "/xhr2"));

const script = new HTMLScriptElement(); script.src = "/page_agent_bundle.js";
check("script.src root-absolute", script.src, P + "/page_agent_bundle.js");
const link = new HTMLLinkElement(); link.href = o("/artifact?uri=a");
check("link.href same-origin absolute", link.href, o(P + "/artifact?uri=a"));
const img = new HTMLImageElement(); img.setAttribute("src", "/light.png");
check("img setAttribute", img.attrs.src, P + "/light.png");
const a = new HTMLElement(); a.setAttribute("data-x", "/not-a-url");
check("non-url attribute untouched", a.attrs["data-x"], "/not-a-url");
a.setAttribute("href", o("/share/abc"));
check("href same-origin absolute via setAttribute", a.attrs.href, o(P + "/share/abc"));
const form = new HTMLFormElement(); form.action = "/submit";
check("form.action", form.action, P + "/submit");

a.innerHTML = '<script src="/a.js"></script><img src="' + P + '/b.png"><img src="//cdn/c.png"><iframe src="/_sidecar_proxy/40805/"></iframe>';
check("innerHTML prefixes root-absolute only", a.innerHTML,
  '<script src="' + P + '/a.js"></script><img src="' + P + '/b.png"><img src="//cdn/c.png"><iframe src="' + P + '/_sidecar_proxy/40805/"></iframe>');
a.innerHTML = '<img src="' + P + '/_sidecar_proxy/40805/a.png"><img src="/proxy/31031/x.png"><a href="https://other.example/y">';
check("innerHTML keeps prefixed sidecar and external", a.innerHTML,
  '<img src="' + P + '/_sidecar_proxy/40805/a.png"><img src="' + P + '/proxy/31031/x.png"><a href="https://other.example/y">');

history.pushState({ a: 1 }, "", "/agent/conv-2");
history.replaceState(null, "", P + "/agent/x");
history.pushState(null, "", "#frag");
history.pushState(null, "", "rel/path");
history.pushState(null, "", "//other.example/x");
history.pushState(null, "");
history.pushState(null, "", "");
check("pushState root-absolute", historyCalls[0][2], P + "/agent/conv-2");
check("replaceState already prefixed", historyCalls[1][2], P + "/agent/x");
check("pushState fragment", historyCalls[2][2], "#frag");
check("pushState relative", historyCalls[3][2], "rel/path");
check("pushState protocol-relative", historyCalls[4][2], "//other.example/x");
check("pushState with url omitted", historyCalls[5][2], undefined);
check("pushState with empty url", historyCalls[6][2], "");

const frame = new HTMLIFrameElement(); frame.src = "http://127.0.0.1:40805/board?x=1";
check("sidecar iframe loopback src", frame.src, ORIGIN + P + "/_sidecar_proxy/40805/board?x=1");
const f2 = new HTMLIFrameElement(); f2.setAttribute("src", "http://localhost:40805/board");
check("sidecar iframe via setAttribute", f2.attrs.src, ORIGIN + P + "/_sidecar_proxy/40805/board");
const f3 = new HTMLIFrameElement(); f3.dataset.testid = "browser-iframe"; f3.src = "http://127.0.0.1:40805/board";
check("browser-iframe left alone", f3.src, "http://127.0.0.1:40805/board");
const f4 = new HTMLIFrameElement(); f4.src = "https://example.com/";
check("external iframe left alone", f4.src, "https://example.com/");

// The patched bundle helpers, exactly as served.
vm.runInThisContext(read("helpers.js"));
const routerBase = (pathname) => { location.pathname = pathname; return $zk(); };
check("zk(): deep route under base", routerBase(P + "/agent/conv-1"), P);
check("zk(): base root", routerBase(P), P);
check("zk(): base root with slash", routerBase(P + "/"), P);
check("zk(): sibling app is not the base", routerBase("/proxy/31031/agent/x"), undefined);
check("zk(): site root", routerBase("/"), undefined);
location.pathname = "/web/abc/x";
const re = window.__AGY_BASE_PATH_RE__;
window.__AGY_BASE_PATH_RE__ = undefined;
check("zk(): without the injected regexp falls back to the upstream one", $zk(), "/web/abc");
window.__AGY_BASE_PATH_RE__ = re;
location.pathname = P + "/agent/conv-1";
check("$ye(): LS base URL", $ye(), ORIGIN + P);

finish();
`

func TestRuntimeShimsInNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the runtime shim JavaScript is not executed")
	}
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", string(injectMainWebUIHTMLAt([]byte(testHTML), testBase)))
	write("helpers.js", "var moa=/^(\\/jetski-devs)?\\/web\\/[^/]+/;\n"+testBundlePatchedHelper+"\n"+testBundlePatchedBase+"\n")
	write("sidecar.html", string(rewriteSidecarHTMLAt([]byte("<html><head></head><body></body></html>"), 40805, testBase)))
	write("harness.cjs", shimHarness)

	for _, mode := range []string{"main", "sidecar"} {
		cmd := exec.Command(node, filepath.Join(dir, "harness.cjs"), dir, mode)
		// The harness replaces globals such as fetch; -r hooks injected through
		// NODE_OPTIONS by an embedding tool would only add noise.
		cmd.Env = append(os.Environ(), "NODE_OPTIONS=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s shim harness failed: %v\n%s", mode, err, out)
		}
	}
}
