package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Conversations of the Antigravity CLI in the WebUI
// ---------------------------------------------------------------------------
//
// The hub's language_server notices the summaries of an Antigravity CLI install
// next to its own data directory by itself and streams them to the WebUI, but
// with a source that the WebUI keeps out of its sidebar, and it only loads a
// conversation's content from its own data directory.  Two things make CLI
// conversations show up and open like the WebUI's own:
//
//   - the mirror (scripts/mirror-cli-conversations.py) keeps a copy of every
//     CLI conversation file in the WebUI's data directory;
//   - one more bundle patch lets the sidebar list conversations whose source is
//     the CLI.
//
// The WebUI loads a conversation into memory the first time it is opened and
// never reads the file again, so a copy the mirror replaced afterwards only
// shows up after a restart of language_server.  The supervisor below restarts
// it while nobody is using the WebUI; the page reconnects by itself, or
// reloads when it cannot.

// cliSummariesWhitelistRe matches the predicate with which the WebUI tells its
// own conversations from those of other apps:
//
//	function dp(a,b){var c=a.source;return!!(c===M.CortexTrajectorySource.UNSPECIFIED||c===M.CortexTrajectorySource.JETBOX||...
//
// A conversation whose source is not in that list ends up in the "external
// summaries": it is left out of the sidebar and only shows up in the
// @-mention search, labelled "from CLI".  The patch adds the CLI source to the
// list.  Like the base-path anchors it is matched structurally, so minified
// renames survive.
var cliSummariesWhitelistRe = regexp.MustCompile(`(\.source;return!!\()([A-Za-z0-9_$]+)===([A-Za-z0-9_$]+)(\.CortexTrajectorySource\.UNSPECIFIED\|\|)`)

// cliSourceName is the source the hub gives conversations it mirrors from the CLI.
const cliSourceName = "CORTEX_TRAJECTORY_SOURCE_CLI"

// patchCLISummariesVisible makes the WebUI list conversations that come from
// the CLI.  A missing anchor is reported once, loudly.
func patchCLISummariesVisible(js []byte) []byte {
	s := string(js)
	switch n := len(cliSummariesWhitelistRe.FindAllString(s, -1)); n {
	case 1:
		return []byte(cliSummariesWhitelistRe.ReplaceAllString(s, "${1}${2}===${3}.CortexTrajectorySource.CLI||${2}===${3}${4}"))
	case 0:
		warnBundleOnce("cli-summaries", "the WebUI bundle's summary whitelist was not recognised, so conversations of the "+
			"CLI stay hidden from the sidebar; update cliSummariesWhitelistRe in this proxy for the current bundle")
	default:
		warnBundleOnce("cli-summaries", "found %d candidates for the WebUI bundle's summary whitelist, none were patched; "+
			"update cliSummariesWhitelistRe in this proxy for the current bundle", n)
	}
	return js
}

// Paths the WebUI page uses to talk to this proxy rather than to language_server.
const (
	activityPath     = "/__agy/activity"
	pingPath         = "/__agy/ping"
	generationHeader = "X-Agy-Generation"
)

// cliConversationsShim is injected into the WebUI's HTML while CLI
// conversations are mirrored.  It does two jobs:
//
//   - it tells the proxy while somebody is at the keyboard, so that
//     language_server is only restarted underneath pages nobody is using;
//   - when the page's connection to language_server goes away and does not
//     come back, it waits for the proxy and reloads the page if language_server
//     was replaced (told apart by the generation embedded here), which is what
//     makes updated copies of conversations that were already opened show up.
//
// Both requests are root-absolute; under a base path the runtime shim prefixes
// them because window.fetch is looked up when they are made.
func cliConversationsShim(generation string) string {
	return fmt.Sprintf(`<script data-agy-cli-mirror-shim>(function(){
  var GEN=%[1]q;
  var lastSent=0,lastInput=Date.now();
  function draft(){
    var els=document.querySelectorAll('[contenteditable="true"],textarea');
    for(var i=0;i<els.length;i++){
      var e=els[i];
      if((e.offsetWidth||e.offsetHeight)&&String(e.value||e.textContent||"").trim())return true;
    }
    return false;
  }
  // Not "scroll": the page scrolls on its own when a conversation opens, and
  // that must not pass for somebody using it.
  ["keydown","pointerdown","input","compositionend","wheel","touchstart","touchmove"].forEach(function(name){
    document.addEventListener(name,function(){lastInput=Date.now();},true);
  });
  function beacon(){
    var now=Date.now();
    if(document.visibilityState!=="visible"||now-lastSent<15000||typeof window.fetch!=="function")return;
    lastSent=now;
    var fresh=now-lastInput<120000;
    window.fetch("%[2]s?input="+(fresh?1:0)+"&draft="+(draft()?1:0),{method:"POST",keepalive:true,cache:"no-store"}).catch(function(){});
  }
  setInterval(beacon,5000);
  document.addEventListener("visibilitychange",function(){lastSent=0;beacon();});
  var Orig=window.WebSocket,live=0,reloading=false;
  if(typeof Orig==="function"){
    window.WebSocket=function(url,protocols){
      var u=typeof url==="string"?url:(url&&url.href)||"";
      var ws=protocols!==undefined?new Orig(url,protocols):new Orig(url);
      if(/\/connect-websocket(?:[?#]|$)/.test(u)){
        live++;
        ws.addEventListener("close",function(){live--;setTimeout(check,3000);});
      }
      return ws;
    };
    window.WebSocket.prototype=Orig.prototype;
    window.WebSocket.CONNECTING=Orig.CONNECTING;
    window.WebSocket.OPEN=Orig.OPEN;
    window.WebSocket.CLOSING=Orig.CLOSING;
    window.WebSocket.CLOSED=Orig.CLOSED;
  }
  function check(){
    if(live>0||reloading)return;
    reloading=true;
    var tries=0;
    (function poll(){
      if(++tries>120){reloading=false;return;}
      window.fetch("%[3]s",{cache:"no-store"}).then(function(r){
        var g=r.headers.get("%[4]s");
        if(r.ok&&g&&g!==String(GEN))location.reload();
        reloading=false;
      },function(){setTimeout(poll,1000);});
    })();
  }
})();</script>
`, generation, activityPath, pingPath, generationHeader)
}

// serveProxyEndpoints answers the two paths the shim uses; ok tells whether
// the request was one of them.
func serveProxyEndpoints(w http.ResponseWriter, r *http.Request, generation string, onActivity func(input, draft bool)) (ok bool) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == pingPath:
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(generationHeader, generation)
		w.WriteHeader(http.StatusNoContent)
		return true
	case r.Method == http.MethodPost && r.URL.Path == activityPath:
		if onActivity != nil {
			q := r.URL.Query()
			onActivity(q.Get("input") == "1", q.Get("draft") == "1")
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

// mirrorReport is what mirror-cli-conversations.py prints with --json.
type mirrorReport struct {
	New              []string          `json:"new"`
	Updated          []string          `json:"updated"`
	Removed          []string          `json:"removed"`
	Unchanged        int               `json:"unchanged"`
	Conflicts        []string          `json:"conflicts"`
	ConflictsOngoing int               `json:"conflicts_ongoing"`
	Busy             []string          `json:"busy"`
	Errors           map[string]string `json:"errors"`
	Reopened         int               `json:"reopened"`
	Error            string            `json:"error"`
}

type cliMirrorOptions struct {
	Source, Dest, State string        // CLI conversations, their copies, the record of installed copies
	Python, Script      string        // how the mirror is run
	Interval            time.Duration // how often the mirror runs
	Settle              time.Duration // wait after a change before a restart
	MinUptime           time.Duration // shortest life of one language_server
	HiddenIdle          time.Duration // no visible page for this long
	VisibleIdle         time.Duration // no typing in a visible page for this long
	InputGrace          time.Duration // typing this recent still counts as use
}

func defaultCLIMirrorOptions() cliMirrorOptions {
	return cliMirrorOptions{
		Python:      "python3",
		Interval:    60 * time.Second,
		Settle:      15 * time.Second,
		MinUptime:   3 * time.Minute,
		HiddenIdle:  90 * time.Second,
		VisibleIdle: 5 * time.Minute,
		InputGrace:  2 * time.Minute,
	}
}

// cliMirrorOptionsFor works out where the CLI's conversations are, where their
// copies go and how the mirror is run.  runtimeDir is the proxy's .runtime
// directory, i.e. the scripts/ directory next to it holds the mirror.
func cliMirrorOptionsFor(interval time.Duration, appDataDir, runtimeDir string) (cliMirrorOptions, error) {
	opt := defaultCLIMirrorOptions()
	if interval > 0 {
		opt.Interval = interval
	}
	opt.Script = filepath.Join(filepath.Dir(runtimeDir), "scripts", "mirror-cli-conversations.py")
	opt.State = filepath.Join(runtimeDir, "cli-mirror-state.json")
	home, err := os.UserHomeDir()
	if err != nil {
		return opt, fmt.Errorf("cannot find the home directory: %w", err)
	}
	opt.Source = envOr("AGY_CLI_CONVERSATIONS_DIR", filepath.Join(home, ".gemini", "antigravity-cli", "conversations"))
	opt.Dest = filepath.Join(home, ".gemini", appDataDir, "conversations")
	if _, err := os.Stat(opt.Script); err != nil {
		return opt, fmt.Errorf("%s is missing; it belongs next to this proxy's main.go", opt.Script)
	}
	if _, err := exec.LookPath(opt.Python); err != nil {
		return opt, fmt.Errorf("%s is needed to mirror the CLI's conversations: %w", opt.Python, err)
	}
	if _, err := os.Stat(opt.Source); err != nil {
		return opt, fmt.Errorf("no Antigravity CLI conversations at %s", opt.Source)
	}
	return opt, nil
}

// runMirror runs the mirror script once.
func runMirror(ctx context.Context, opt cliMirrorOptions, skip []string) (mirrorReport, error) {
	var report mirrorReport
	args := []string{"-I", opt.Script, "--source", opt.Source, "--dest", opt.Dest, "--state", opt.State, "--json"}
	if len(skip) > 0 {
		args = append(args, append([]string{"--skip"}, skip...)...)
	}
	cmd := exec.CommandContext(ctx, opt.Python, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	name := opt.Python + " " + filepath.Base(opt.Script)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return report, fmt.Errorf("mirror interrupted: %w", ctx.Err())
		}
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return report, fmt.Errorf("%s: %v: %s", name, err, detail)
		}
		return report, fmt.Errorf("%s: %w", name, err)
	}
	line := strings.TrimSpace(stdout.String())
	if i := strings.LastIndexByte(line, '\n'); i >= 0 {
		line = line[i+1:]
	}
	if err := json.Unmarshal([]byte(line), &report); err != nil {
		return report, fmt.Errorf("%s printed no report: %w", name, err)
	}
	if report.Error != "" {
		return report, fmt.Errorf("%s: %s", name, report.Error)
	}
	return report, nil
}

// logMirrorReport prints what a mirror run did, when it did something.
func logMirrorReport(logger *log.Logger, report mirrorReport) {
	for _, err := range report.sortedErrors() {
		logger.Printf("[cli-mirror] %s skipped: %s", err.id, err.message)
	}
	if len(report.New)+len(report.Updated)+len(report.Removed)+len(report.Conflicts) == 0 {
		return
	}
	logger.Printf("[cli-mirror] %d new, %d updated, %d removed, %d unchanged", len(report.New), len(report.Updated),
		len(report.Removed), report.Unchanged)
	if len(report.Busy) > 0 {
		logger.Printf("[cli-mirror] %d left alone (in use)", len(report.Busy))
	}
	if report.Reopened > 0 {
		logger.Printf("[cli-mirror] %d of the updated copies the WebUI had already loaded; they show the new content "+
			"once language_server has been restarted", report.Reopened)
	}
	for _, id := range report.Conflicts {
		logger.Printf("[cli-mirror] %s was continued in the WebUI; that copy is kept and no longer follows the CLI", id)
	}
}

type mirrorError struct{ id, message string }

func (r mirrorReport) sortedErrors() []mirrorError {
	out := make([]mirrorError, 0, len(r.Errors))
	for id, message := range r.Errors {
		out = append(out, mirrorError{id, message})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// cliMirror runs the mirror while the WebUI is up and decides when
// language_server should be restarted so that the WebUI drops the copies it
// has loaded.
type cliMirror struct {
	opt    cliMirrorOptions
	hub    *sidecarPortRegistry
	logger *log.Logger
	now    func() time.Time // the clock; tests replace it

	mu         sync.Mutex
	busy       bool            // a mirror run is in progress
	stale      time.Time       // a loaded copy was replaced at this time (zero = none)
	hubRunning map[string]bool // conversations with a turn in progress in the WebUI
	lastInput  time.Time       // last sign of somebody typing
	lastSeen   time.Time       // last sign of a visible page
}

func newCLIMirror(opt cliMirrorOptions, hub *sidecarPortRegistry, logger *log.Logger) *cliMirror {
	m := &cliMirror{opt: opt, hub: hub, logger: logger, hubRunning: map[string]bool{}, now: time.Now}
	// A page that is open right now counts as in use until it says otherwise.
	m.lastInput, m.lastSeen = m.now(), m.now()
	return m
}

// noteActivity records a beacon from a WebUI page.
func (m *cliMirror) noteActivity(input, draft bool) {
	now := m.now()
	m.mu.Lock()
	m.lastSeen = now
	if input || draft {
		m.lastInput = now
	}
	m.mu.Unlock()
}

// skipList returns the conversations the WebUI is working in; their copies
// must not be replaced while a turn may still be written to them.
func (m *cliMirror) skipList() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	skip := make([]string, 0, len(m.hubRunning))
	for id, running := range m.hubRunning {
		if running {
			skip = append(skip, id)
		}
	}
	return skip
}

// applySummaries folds one frame of the hub's summary stream into hubRunning.
// The first frame of a connection carries every conversation, later ones only
// what changed.  Conversations the hub merely mirrors from the CLI carry the
// CLI's status too, so a session running in a terminal does not count.
func (m *cliMirror) applySummaries(payload []byte, full bool) {
	var msg struct {
		Updates map[string]struct {
			Status string `json:"status"`
			Source string `json:"source"`
		} `json:"updates"`
		Deletes []string `json:"deletes"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if full {
		m.hubRunning = map[string]bool{}
	}
	for id, s := range msg.Updates {
		if s.Status != "" && s.Status != "CASCADE_RUN_STATUS_IDLE" && s.Source != cliSourceName {
			m.hubRunning[id] = true
		} else {
			delete(m.hubRunning, id)
		}
	}
	for _, id := range msg.Deletes {
		delete(m.hubRunning, id)
	}
}

// watchHub follows the hub's summary stream until ctx is done.
func (m *cliMirror) watchHub(ctx context.Context) {
	for ctx.Err() == nil {
		resp, err := m.hub.openSubscribeStream(ctx, "JetboxSubscribeToSummaries")
		if err == nil {
			full := true
			for ctx.Err() == nil {
				flags, payload, frameErr := readConnectFrame(resp.Body)
				if frameErr != nil {
					break
				}
				if flags == 0 { // uncompressed JSON message
					m.applySummaries(payload, full)
					full = false
				}
				if flags&0x02 != 0 { // end-of-stream trailer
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

// run runs the mirror once and remembers when a loaded copy was replaced.
func (m *cliMirror) run(ctx context.Context) {
	m.mu.Lock()
	m.busy = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.busy = false
		m.mu.Unlock()
	}()
	report, err := runMirror(ctx, m.opt, m.skipList())
	if err != nil {
		if ctx.Err() == nil {
			m.logger.Printf("[cli-mirror] WARN: %v", err)
		}
		return
	}
	logMirrorReport(m.logger, report)
	if report.Reopened > 0 {
		m.mu.Lock()
		if m.stale.IsZero() {
			m.stale = m.now()
		}
		m.mu.Unlock()
	}
}

// restartDue reports whether language_server should be restarted now.
func (m *cliMirror) restartDue(now, lsStarted time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy || m.stale.IsZero() || len(m.hubRunning) > 0 {
		return false
	}
	if now.Sub(m.stale) < m.opt.Settle || now.Sub(lsStarted) < m.opt.MinUptime {
		return false
	}
	// Somebody typing, or with a half-written prompt, is using the WebUI.  A
	// page merely left open in the foreground is not, after a while.
	if now.Sub(m.lastInput) < m.opt.InputGrace {
		return false
	}
	return now.Sub(m.lastSeen) >= m.opt.HiddenIdle || now.Sub(m.lastInput) >= m.opt.VisibleIdle
}

// supervise mirrors periodically and asks for a restart on the channel when a
// replaced copy needs one and nobody is using the WebUI.  It returns when ctx
// is done or after asking.
func (m *cliMirror) supervise(ctx context.Context, restart chan<- struct{}, lsStarted time.Time) {
	go m.watchHub(ctx)
	mirrorTick := time.NewTicker(m.opt.Interval)
	defer mirrorTick.Stop()
	checkTick := time.NewTicker(5 * time.Second)
	defer checkTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-mirrorTick.C:
			go m.run(ctx)
		case <-checkTick.C:
			if m.restartDue(time.Now(), lsStarted) {
				select {
				case restart <- struct{}{}:
				default:
				}
				return
			}
		}
	}
}
