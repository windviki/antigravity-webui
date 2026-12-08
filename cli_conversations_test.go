package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The predicate with which the official bundle sorts summaries into the
// WebUI's own and external ones (names as minified in the bundle).
const testCLIPredicate = `var M={CortexTrajectorySource:{UNSPECIFIED:0,CLI:17,JETBOX:1,CIDER:2,AGENT_API:3}};` +
	`function dp(a,b){var c=a.source;return!!(c===M.CortexTrajectorySource.UNSPECIFIED||c===M.CortexTrajectorySource.JETBOX||c===M.CortexTrajectorySource.CIDER||a.annotations?.tags?.includes("proactive")||a.source===M.CortexTrajectorySource.AGENT_API&&b&&(a=Vo(a))&&a in b)}` +
	`const mainBundleMarker=window.__APP_CONFIG__?.isRemoteControl;`

func TestPatchCLISummariesVisible(t *testing.T) {
	patched := string(patchCLISummariesVisible([]byte(testCLIPredicate)))
	want := `return!!(c===M.CortexTrajectorySource.CLI||c===M.CortexTrajectorySource.UNSPECIFIED||`
	if !strings.Contains(patched, want) {
		t.Fatalf("the CLI source was not added to the whitelist:\n%s", patched)
	}
	if strings.Count(patched, "CortexTrajectorySource.CLI") != 1 {
		t.Fatalf("the whitelist was patched more than once:\n%s", patched)
	}
	head := patched[:strings.Index(patched, "function dp")]
	if head != testCLIPredicate[:strings.Index(testCLIPredicate, "function dp")] {
		t.Fatalf("code before the predicate changed")
	}
	tail := `c===M.CortexTrajectorySource.JETBOX||`
	if patched[strings.LastIndex(patched, tail):] != testCLIPredicate[strings.LastIndex(testCLIPredicate, tail):] {
		t.Fatalf("code after the predicate changed")
	}

	// The whole-bundle entry point only patches when asked to.
	withCLI := string(patchWebUIBundleWith([]byte(testBundle+testCLIPredicate), true))
	if !strings.Contains(withCLI, "CortexTrajectorySource.CLI||") {
		t.Fatalf("patchWebUIBundleWith(…, true) left the whitelist alone")
	}
	without := string(patchWebUIBundleWith([]byte(testBundle+testCLIPredicate), false))
	if strings.Contains(without, "CortexTrajectorySource.CLI||") {
		t.Fatalf("patchWebUIBundleWith(…, false) patched the whitelist")
	}
	if !strings.Contains(without, testBundlePatchedHelper) {
		t.Fatalf("the base-path patches no longer apply")
	}

	for name, js := range map[string]string{
		"no anchor":     testBundle,
		"two anchors":   testCLIPredicate + `function dq(x,y){var z=x.source;return!!(z===N.CortexTrajectorySource.UNSPECIFIED||false)}`,
		"other keyword": `function dp(a){var c=a.source;return!!(c===M.Other.UNSPECIFIED||false)}`,
	} {
		if got := string(patchCLISummariesVisible([]byte(js))); got != js {
			t.Errorf("%s: bundle was changed", name)
		}
	}
}

// The patched predicate, executed as the WebUI would.
const cliPredicateHarness = `"use strict";
const vm = require("vm"), fs = require("fs");
const src = fs.readFileSync(process.argv[2], "utf8");
globalThis.window = globalThis;
vm.runInThisContext(src);
const S = M.CortexTrajectorySource;
let failures = 0;
function check(label, got, want) {
  if (got !== want) { failures++; console.log("FAIL " + label + ": got " + got + ", want " + want); }
}
// Messages as the WebUI holds them: numeric enum values, a field that the
// hub left out being 0.
check("CLI conversation is listed", dp({ source: S.CLI }), true);
check("own conversation is listed", dp({ source: S.UNSPECIFIED }), true);
check("jetbox conversation is listed", dp({ source: S.JETBOX }), true);
check("IDE conversation stays external", dp({ source: 4 }), false);
console.log(failures ? failures + " check(s) FAILED" : "predicate checks passed");
process.exit(failures ? 1 : 0);
`

func TestPatchedCLIPredicateInNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the patched predicate is not executed")
	}
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("predicate.js", string(patchCLISummariesVisible([]byte(testCLIPredicate))))
	write("harness.cjs", cliPredicateHarness)
	cmd := exec.Command(node, filepath.Join(dir, "harness.cjs"), filepath.Join(dir, "predicate.js"))
	cmd.Env = append(os.Environ(), "NODE_OPTIONS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("predicate harness failed: %v\n%s", err, out)
	}
}

// cliShimHarness executes cliConversationsShim against a fake page: a fake
// clock and timers, a recording fetch, WebSocket objects whose close event can
// be fired by the test, and a count of location.reload() calls.
const cliShimHarness = `"use strict";
const vm = require("vm"), fs = require("fs");
const html = fs.readFileSync(process.argv[2], "utf8");
const src = html.match(/<script data-agy-cli-mirror-shim>([\s\S]*?)<\/script>/)[1];
const realImmediate = setImmediate;
const microtasks = () => new Promise((r) => realImmediate(r));

let now = 1000000;
Date.now = () => now;
const timers = [];
function later(fn, ms, interval) { const t = { at: now + ms, fn, interval: interval || 0 }; timers.push(t); return t; }
global.setTimeout = (fn, ms) => later(fn, ms, 0);
global.setInterval = (fn, ms) => later(fn, ms, ms);
function advance(ms) {
  const end = now + ms;
  for (;;) {
    timers.sort((a, b) => a.at - b.at);
    const t = timers[0];
    if (!t || t.at > end) break;
    now = t.at;
    if (t.interval) t.at += t.interval; else timers.shift();
    t.fn();
  }
  now = end;
}

const listeners = {};
let drafts = [];
const document = {
  visibilityState: "visible",
  addEventListener(name, fn) { (listeners[name] = listeners[name] || []).push(fn); },
  querySelectorAll() { return drafts; },
};
const fire = (name) => (listeners[name] || []).forEach((fn) => fn());

class FakeWebSocket {
  constructor(url) { this.url = url; this.listeners = {}; sockets.push(this); }
  addEventListener(name, fn) { (this.listeners[name] = this.listeners[name] || []).push(fn); }
  drop() { (this.listeners.close || []).forEach((fn) => fn()); }
}
FakeWebSocket.CONNECTING = 0; FakeWebSocket.OPEN = 1; FakeWebSocket.CLOSING = 2; FakeWebSocket.CLOSED = 3;
const sockets = [];
let reloaded = 0;
const requests = [];
let pings = [];            // what /__agy/ping answers from now on, one entry per request
global.fetch = (input, init) => {
  const u = String(input);
  requests.push({ url: u, method: (init && init.method) || "GET" });
  if (u.indexOf("/__agy/ping") !== -1) {
    const next = pings.length ? pings.shift() : { ok: true, gen: "boot-7" };
    if (next === "down") return Promise.reject(new TypeError("Failed to fetch"));
    return Promise.resolve({ ok: next.ok, headers: { get: (h) => (next.gen == null ? null : String(next.gen)) } });
  }
  return Promise.resolve({ ok: true, headers: { get: () => null } });
};
Object.assign(globalThis, { window: globalThis, document, location: { reload() { reloaded++; } }, WebSocket: FakeWebSocket });
vm.runInThisContext(src);

let failures = 0;
function check(label, got, want) {
  if (got !== want) { failures++; console.log("FAIL " + label + ": got " + JSON.stringify(got) + ", want " + JSON.stringify(want)); }
}
const activity = () => requests.filter((r) => r.url.indexOf("/__agy/activity") !== -1);
const pingCount = () => requests.filter((r) => r.url.indexOf("/__agy/ping") !== -1).length;
const rpc = () => new WebSocket("wss://webui.example.com/proxy/3103/connect-websocket?x=1");

(async () => {
  check("WebSocket is wrapped", WebSocket !== FakeWebSocket, true);
  const other = new WebSocket("wss://other.example/ws");
  other.drop();
  advance(4000);
  check("a socket that is not the RPC connection never triggers a reload", pingCount(), 0);

  const a = rpc();
  check("static members are kept", WebSocket.OPEN, 1);
  check("instanceof still works", a instanceof WebSocket, true);
  a.drop();
  advance(2999);
  check("nothing happens before the grace period", pingCount(), 0);
  const b = rpc();           // the page reconnected by itself within 3 seconds
  advance(1);
  await microtasks();
  check("a page that reconnected is left alone", pingCount(), 0);
  b.drop();
  advance(3000);
  await microtasks();
  check("same generation: no reload", reloaded, 0);
  check("one ping for a closed connection", pingCount(), 1);
  check("the ping bypasses the cache", requests.filter((r) => r.url.indexOf("/__agy/ping") !== -1).length >= 1, true);

  // language_server is restarted underneath the page: the proxy is gone for a
  // moment, then back with a new generation.
  const c = rpc();
  c.drop();
  pings = ["down", "down", { ok: true, gen: "8" }];
  advance(3000); await microtasks();
  check("no reload while the proxy is down", reloaded, 0);
  advance(1000); await microtasks();
  check("still no reload while the proxy is down", reloaded, 0);
  advance(1000); await microtasks();
  check("the ping is retried every second while the proxy is down", pingCount(), 4);
  check("reloaded once the proxy is back with a new generation", reloaded, 1);

  // The socket dropped for another reason: the proxy is there and nothing changed.
  const d = rpc();
  d.drop();
  pings = [{ ok: true, gen: "boot-7" }];
  advance(3000); await microtasks();
  check("the proxy being back without a restart is not a reason to reload", reloaded, 1);
  const e = rpc();                                      // and the watchdog keeps working afterwards
  e.drop();
  pings = [{ ok: true, gen: "9" }];
  advance(3000); await microtasks();
  check("a later restart still reloads", reloaded, 2);

  // --- beacons -----------------------------------------------------------------
  const seen = () => activity().length;
  let base = seen();
  advance(15000);                                       // the clock ticks every 5 s; it sends every 15 s
  check("a visible page reports every 15 s", seen() - base, 1);
  let last = activity()[activity().length - 1];
  check("typing counts as use", /input=1/.test(last.url) && /draft=0/.test(last.url), true);
  check("beacons are POSTed", last.method, "POST");
  check("scrolling is not taken for typing", (listeners.scroll || []).length, 0);
  fire("keydown");
  advance(5000);
  check("typing does not send extra beacons", seen() - base, 1);
  advance(10000);
  check("then again", seen() - base, 2);

  now += 10 * 60 * 1000;                                // left alone for ten minutes
  advance(15000);
  last = activity()[activity().length - 1];
  check("without typing the page only reports as seen", /input=0/.test(last.url) && /draft=0/.test(last.url), true);

  drafts = [{ offsetWidth: 100, offsetHeight: 20, textContent: "  half-written prompt " }];
  advance(15000);
  last = activity()[activity().length - 1];
  check("a half-written prompt counts as use", /input=0/.test(last.url) && /draft=1/.test(last.url), true);

  document.visibilityState = "hidden";
  base = seen();
  fire("visibilitychange");
  advance(60000);
  check("a hidden page reports nothing", seen() - base, 0);
  document.visibilityState = "visible";
  fire("visibilitychange");
  check("coming back reports at once", seen() - base, 1);

  console.log(failures ? failures + " shim check(s) FAILED" : "all cli shim checks passed");
  process.exit(failures ? 1 : 0);
})();
`

func TestCLIConversationsShimInNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the shim's JavaScript is not executed")
	}
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", string(injectMainWebUIHTMLWith([]byte(testHTML), testBase, cliConversationsShim("boot-7"))))
	write("harness.cjs", cliShimHarness)
	cmd := exec.Command(node, filepath.Join(dir, "harness.cjs"), filepath.Join(dir, "index.html"))
	cmd.Env = append(os.Environ(), "NODE_OPTIONS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cli shim harness failed: %v\n%s", err, out)
	}
}

func TestProxyCLIPatchAndEndpoints(t *testing.T) {
	js := []byte(testBundle + testCLIPredicate)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(testHTML))
		case "/main.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(js)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)

	var beacons []string
	newHandler := func(cli bool) http.Handler {
		return buildProxyHandlerWithOptions(target, "csrf", nil, proxyOptions{
			cliConversations: cli,
			generation:       "boot-7",
			base:             "/proxy/3103",
			onActivity: func(input, draft bool) {
				beacons = append(beacons, fmt.Sprintf("input=%t draft=%t", input, draft))
			},
		})
	}
	get := func(h http.Handler, method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}

	on := newHandler(true)
	if rec := get(on, http.MethodGet, "/__agy/ping"); rec.Code != http.StatusNoContent || rec.Header().Get(generationHeader) != "boot-7" {
		t.Fatalf("ping: status %d, generation %q", rec.Code, rec.Header().Get(generationHeader))
	}
	if rec := get(on, http.MethodPost, "/__agy/activity?input=1&draft=0"); rec.Code != http.StatusNoContent {
		t.Fatalf("activity: status %d", rec.Code)
	}
	if rec := get(on, http.MethodPost, "/__agy/activity?input=0&draft=1"); rec.Code != http.StatusNoContent {
		t.Fatalf("activity: status %d", rec.Code)
	}
	if len(beacons) != 2 || beacons[0] != "input=true draft=false" || beacons[1] != "input=false draft=true" {
		t.Fatalf("beacons: %v", beacons)
	}
	if rec := get(on, http.MethodGet, "/"); !strings.Contains(rec.Body.String(), `data-agy-cli-mirror-shim`) || !strings.Contains(rec.Body.String(), `var GEN="boot-7";`) {
		t.Fatalf("the HTML does not carry the CLI shim")
	}
	if rec := get(on, http.MethodGet, "/main.js"); !strings.Contains(rec.Body.String(), "CortexTrajectorySource.CLI||") || !strings.Contains(rec.Body.String(), testBundlePatchedHelper) {
		t.Fatalf("main.js has the base-path patches and the CLI patch only together")
	}
	if rec := get(on, http.MethodGet, "/__agy/nothing"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown /__agy paths are passed on to language_server, got %d", rec.Code)
	}

	off := newHandler(false)
	if rec := get(off, http.MethodGet, "/__agy/ping"); rec.Code != http.StatusNotFound {
		t.Fatalf("without the feature the endpoints do not exist, got %d", rec.Code)
	}
	if rec := get(off, http.MethodGet, "/"); strings.Contains(rec.Body.String(), "cli-mirror-shim") {
		t.Fatalf("the HTML carries the CLI shim although the feature is off")
	}
	if rec := get(off, http.MethodGet, "/main.js"); strings.Contains(rec.Body.String(), "CortexTrajectorySource.CLI||") || !strings.Contains(rec.Body.String(), testBundlePatchedHelper) {
		t.Fatalf("without the feature only the base-path patches apply")
	}
}

func TestApplySummaries(t *testing.T) {
	m := newCLIMirror(defaultCLIMirrorOptions(), nil, log.New(io.Discard, "", 0))
	frame := func(body string) { m.applySummaries([]byte(body), true) }
	incremental := func(body string) { m.applySummaries([]byte(body), false) }

	frame(`{"updates":{"own":{"status":"CASCADE_RUN_STATUS_RUNNING"},"cli":{"status":"CASCADE_RUN_STATUS_RUNNING","source":"CORTEX_TRAJECTORY_SOURCE_CLI"},"idle":{"status":"CASCADE_RUN_STATUS_IDLE"}}}`)
	if got := m.skipList(); len(got) != 1 || got[0] != "own" {
		t.Fatalf("only the WebUI's own run counts, got %v", got)
	}
	incremental(`{"updates":{"own":{"status":"CASCADE_RUN_STATUS_IDLE"}},"deletes":[]}`)
	if got := m.skipList(); len(got) != 0 {
		t.Fatalf("a finished turn no longer blocks, got %v", got)
	}
	incremental(`{"updates":{"second":{"status":"CASCADE_RUN_STATUS_CANCELING"}}}`)
	incremental(`{"updates":{"second":{"status":"CASCADE_RUN_STATUS_IDLE","source":"CORTEX_TRAJECTORY_SOURCE_CLI"}}}`)
	if got := m.skipList(); len(got) != 0 {
		t.Fatalf("a conversation that became a mirrored one no longer counts, got %v", got)
	}
	incremental(`{"updates":{"third":{"status":"CASCADE_RUN_STATUS_RUNNING"}}}`)
	incremental(`{"deletes":["third"]}`)
	if got := m.skipList(); len(got) != 0 {
		t.Fatalf("a deleted conversation no longer counts, got %v", got)
	}
	incremental(`not json`)
	frame(`{"updates":{}}`)
}

func TestCLIMirrorRestartDue(t *testing.T) {
	opt := defaultCLIMirrorOptions()
	discard := log.New(io.Discard, "", 0)
	// A mirror with a clock the test moves; language_server came up an hour ago.
	newMirror := func(clock *time.Time) *cliMirror {
		m := newCLIMirror(opt, nil, discard)
		m.now = func() time.Time { return *clock }
		m.lastInput, m.lastSeen = *clock, *clock
		return m
	}
	longAgo := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := longAgo.Add(time.Hour)
	lsStarted := longAgo
	m := newMirror(&clock)
	stale := func() { m.mu.Lock(); m.stale = clock.Add(-10 * time.Minute); m.mu.Unlock() }
	advance := func(d time.Duration, beacons ...func()) {
		for ; d > 0; d -= 15 * time.Second { // beacons arrive every 15 s while a page is visible
			step := 15 * time.Second
			if d < step {
				step = d
			}
			clock = clock.Add(step)
			for _, b := range beacons {
				b()
			}
		}
	}

	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart without a replaced copy")
	}
	stale()
	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart before the replaced copy settled")
	}
	visible := func() { m.noteActivity(false, false) }
	typing := func() { m.noteActivity(true, false) }

	// A visible page, typing all the time: never.
	advance(20*time.Minute, typing)
	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart while somebody is typing on a visible page")
	}

	// A visible page where nobody typed for five minutes.
	clock, lsStarted = longAgo.Add(time.Hour), longAgo
	m = newMirror(&clock)
	stale()
	advance(4*time.Minute+45*time.Second, visible)
	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart on a visible page less than %v after the last keystroke", opt.VisibleIdle)
	}
	advance(15*time.Second, visible)
	if !m.restartDue(clock, lsStarted) {
		t.Fatalf("no restart on a visible page %v after the last keystroke", opt.VisibleIdle)
	}

	// A page put in the background: sooner.
	clock, lsStarted = longAgo.Add(time.Hour), longAgo
	m = newMirror(&clock)
	stale()
	advance(opt.InputGrace-time.Second, visible)
	clock = clock.Add(opt.HiddenIdle + time.Second) // hidden from now on, nothing arrives
	if !m.restartDue(clock, lsStarted) {
		t.Fatalf("no restart %v after the page went into the background", opt.HiddenIdle)
	}

	// A half-written prompt keeps the hub until it is dealt with.
	clock, lsStarted = longAgo.Add(time.Hour), longAgo
	m = newMirror(&clock)
	stale()
	advance(2*time.Minute, visible)
	m.noteActivity(false, true)
	clock = clock.Add(opt.HiddenIdle + time.Second)
	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart %v after a page reported a half-written prompt", opt.HiddenIdle)
	}
	clock = clock.Add(opt.InputGrace)
	if !m.restartDue(clock, lsStarted) {
		t.Fatalf("no restart %v after a page reported a half-written prompt", opt.InputGrace+opt.HiddenIdle)
	}

	// A young language_server is left alone whatever the pages do.
	clock = longAgo.Add(time.Hour)
	lsStarted = clock.Add(-time.Minute)
	m = newMirror(&clock)
	stale()
	clock = clock.Add(opt.HiddenIdle + time.Second)
	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart before language_server's minimum uptime of %v", opt.MinUptime)
	}
	advance(opt.MinUptime)
	if !m.restartDue(clock, lsStarted) {
		t.Fatalf("no restart once language_server is %v old", opt.MinUptime)
	}

	// A turn in progress in the WebUI, or a mirror run, always wins.
	m.applySummaries([]byte(`{"updates":{"x":{"status":"CASCADE_RUN_STATUS_RUNNING"}}}`), true)
	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart while a turn runs in the WebUI")
	}
	m.applySummaries([]byte(`{"updates":{"x":{"status":"CASCADE_RUN_STATUS_IDLE"}}}`), false)
	m.mu.Lock()
	m.busy = true
	m.mu.Unlock()
	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart while the mirror is running")
	}
	m.mu.Lock()
	m.busy = false
	m.stale = time.Time{}
	m.mu.Unlock()
	if m.restartDue(clock, lsStarted) {
		t.Fatalf("restart after the replaced copy was dealt with")
	}
}

func TestRunMirror(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed: the mirror script is not run")
	}
	root := t.TempDir()
	source, dest := filepath.Join(root, "cli", "conversations"), filepath.Join(root, "webui", "conversations")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("scripts", "mirror-cli-conversations.py")
	create := func(cid string, steps int) {
		code := fmt.Sprintf(`import sqlite3, sys
con = sqlite3.connect(sys.argv[1])
con.execute("create table steps(idx integer primary key)")
con.executemany("insert into steps values (?)", [(i,) for i in range(%d)])
con.commit()
con.close()`, steps)
		cmd := exec.Command(python, "-I", "-c", code, filepath.Join(source, cid+".db"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create conversation: %v\n%s", err, out)
		}
	}
	create("aaaaaaaa-0000-0000-0000-000000000000", 3)
	opt := defaultCLIMirrorOptions()
	opt.Python, opt.Script = python, script
	opt.Source, opt.Dest, opt.State = source, dest, filepath.Join(root, "state.json")

	report, err := runMirror(context.Background(), opt, nil)
	if err != nil {
		t.Fatalf("runMirror: %v", err)
	}
	if len(report.New) != 1 || report.Unchanged != 0 {
		t.Fatalf("first run: %+v", report)
	}
	create("bbbbbbbb-0000-0000-0000-000000000000", 5)
	report, err = runMirror(context.Background(), opt, []string{"aaaaaaaa-0000-0000-0000-000000000000"})
	if err != nil {
		t.Fatalf("runMirror: %v", err)
	}
	if len(report.New) != 1 || report.Unchanged != 1 || len(report.Busy) != 1 {
		t.Fatalf("second run: %+v", report)
	}
	if _, err := os.Stat(filepath.Join(dest, "bbbbbbbb-0000-0000-0000-000000000000.db")); err != nil {
		t.Fatalf("the new conversation was not mirrored: %v", err)
	}

	opt.Source = filepath.Join(root, "nowhere")
	if _, err := runMirror(context.Background(), opt, nil); err == nil || !strings.Contains(err.Error(), "source directory") {
		t.Fatalf("a missing CLI directory must be reported, got %v", err)
	}
	opt.Source, opt.Python = source, filepath.Join(root, "no-such-python")
	if _, err := runMirror(context.Background(), opt, nil); err == nil {
		t.Fatalf("a mirror that cannot run must be reported")
	}

	var logged bytes.Buffer
	logMirrorReport(log.New(&logged, "", 0), mirrorReport{Unchanged: 3})
	if logged.Len() != 0 {
		t.Fatalf("a run that changed nothing is not logged: %q", logged.String())
	}
	logMirrorReport(log.New(&logged, "", 0), mirrorReport{New: []string{"a"}, Updated: []string{"b"}, Removed: []string{"c"}, Unchanged: 3,
		Conflicts: []string{"d"}, Busy: []string{"e", "f"}, Reopened: 1, Errors: map[string]string{"z": "locked", "y": "busy"}})
	for _, want := range []string{"1 new, 1 updated, 1 removed, 3 unchanged", "2 left alone", "1 of the updated copies", "d was continued", "y skipped: busy", "z skipped: locked"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logged.String())
		}
	}
}

// TestMirrorScript runs the mirror script's own test suite, so that
// `go test ./...` covers it.
func TestMirrorScript(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed: the mirror script is not tested")
	}
	cmd := exec.Command(python, "-I", filepath.Join("scripts", "test_mirror_cli_conversations.py"))
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mirror script tests failed: %v\n%s", err, out)
	}
}

func TestCLIMirrorOptionsFor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cliDir := filepath.Join(t.TempDir(), "cli", "conversations")
	t.Setenv("AGY_CLI_CONVERSATIONS_DIR", cliDir)
	root := t.TempDir()
	if _, err := cliMirrorOptionsFor(90*time.Second, "antigravity", filepath.Join(root, ".runtime")); err == nil || !strings.Contains(err.Error(), "is missing") {
		t.Fatalf("the mirror script is looked up next to .runtime, got %v", err)
	}
	script, err := os.ReadFile(filepath.Join("scripts", "mirror-cli-conversations.py"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "mirror-cli-conversations.py"), script, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cliMirrorOptionsFor(0, "antigravity", filepath.Join(root, ".runtime")); err == nil || !strings.Contains(err.Error(), "no Antigravity CLI conversations") {
		t.Fatalf("a missing CLI directory must be reported, got %v", err)
	}
	if err := os.MkdirAll(cliDir, 0o700); err != nil {
		t.Fatal(err)
	}
	opt, err := cliMirrorOptionsFor(90*time.Second, "antigravity", filepath.Join(root, ".runtime"))
	if err != nil {
		t.Fatalf("cliMirrorOptionsFor: %v", err)
	}
	if opt.Interval != 90*time.Second || opt.Source != cliDir ||
		opt.Dest != filepath.Join(home, ".gemini", "antigravity", "conversations") ||
		opt.State != filepath.Join(root, ".runtime", "cli-mirror-state.json") ||
		opt.Script != filepath.Join(root, "scripts", "mirror-cli-conversations.py") {
		t.Fatalf("unexpected options: %+v", opt)
	}
	if opt, err := cliMirrorOptionsFor(0, "antigravity", filepath.Join(root, ".runtime")); err != nil || opt.Interval != defaultCLIMirrorOptions().Interval {
		t.Fatalf("a non-positive interval keeps the default, got %v (interval %v)", err, opt.Interval)
	}
}
