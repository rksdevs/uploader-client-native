package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- fake gateway + live_service (contract: liveSessionHandlers.js, live_service ingest.go) ---

type fakeLiveAnswer struct {
	status int
	body   string
	header map[string]string
	// sessionStatus, when set, is applied to the session before answering (a server-side end).
	sessionStatus string
}

type fakeLiveSession struct {
	id, deviceID, server string
	start                int64
	data                 []byte
	status               string
	token                string
	tokens               int
	preprocessID         int
	finalLogIDs          []int
	gone                 bool
	source               string
	finalizeOutcome      string // "" = null
}

type fakeLiveEnd struct {
	id, reason string
	force      bool
}

type fakeLiveServer struct {
	t                *testing.T
	mu               sync.Mutex
	now              func() time.Time
	apiToken         string
	allowed          bool
	sessions         map[string]*fakeLiveSession
	order            []string
	creates          []liveCreateRequest
	ends             []fakeLiveEnd
	calls            map[string]int
	ingestRaw        []int
	ingestScript     []fakeLiveAnswer
	hbScript         []fakeLiveAnswer
	createScript     []fakeLiveAnswer
	statusScript     []fakeLiveAnswer
	apiTokenOnIngest bool
	requests         int
	oldGateway       bool   // no session.finalizeOutcome in the answers
	down             bool   // every request answers 503 (server unreachable)
	endStatus        int    // when set, end answers this status
	onCreate         func() // runs inside create, before the answer (under f.mu)
	stream           map[string]any // GET /config `stream`; nil = left out (an older gateway)
}

func newFakeLiveServer(t *testing.T, now func() time.Time) (*fakeLiveServer, *httptest.Server) {
	f := &fakeLiveServer{t: t, now: now, apiToken: "acct-token-0123456789", allowed: true,
		sessions: map[string]*fakeLiveSession{}, calls: map[string]int{}}
	mux := http.NewServeMux()
	p := "/api/v5/uploader/live"
	mux.HandleFunc("GET "+p+"/config", f.gw("config", f.config))
	mux.HandleFunc("POST "+p+"/sessions", f.gw("create", f.create))
	mux.HandleFunc("POST "+p+"/sessions/{id}/token", f.gw("token", f.token))
	mux.HandleFunc("POST "+p+"/sessions/{id}/end", f.gw("end", f.end))
	mux.HandleFunc("GET "+p+"/sessions/{id}/status", f.gw("status", f.status))
	mux.HandleFunc("POST "+p+"/ingest/{id}", f.ingest)
	mux.HandleFunc("POST "+p+"/ingest/{id}/heartbeat", f.heartbeat)
	mux.HandleFunc("GET /api/v5/uploader/auto-upload-verify", f.gw("verify", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, 200, map[string]any{"premium": true, "liveTester": true})
	}))
	mux.HandleFunc("GET /api/v5/uploader/preprocess-status/{id}", f.gw("instances", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, 200, map[string]any{"instances": []map[string]any{{"name": "Icecrown Citadel"}, {"name": "Ruby Sanctum"}}})
	}))
	mux.HandleFunc("POST /api/v5/uploader/enqueue-jobs", f.gw("enqueue", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, 400, map[string]any{"message": "test refuses"})
	}))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests++
		down := f.down
		f.mu.Unlock()
		if down {
			writeTestJSON(w, 503, map[string]any{"code": "LIVE_SERVICE_UNAVAILABLE"})
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return f, ts
}

func writeTestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeLiveServer) gw(name string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls[name]++
		f.mu.Unlock()
		if r.Header.Get("X-API-Token") != f.apiToken || r.Header.Get(nativeUploaderClientHeader) != "1" {
			writeTestJSON(w, 401, map[string]any{"code": "INVALID_TOKEN"})
			return
		}
		h(w, r)
	}
}

func (f *fakeLiveServer) view(s *fakeLiveSession) map[string]any {
	v := map[string]any{"id": s.id, "serverName": s.server, "status": s.status, "ended": !liveStatusAcceptsChunks(s.status),
		"startOffset": s.start, "ackedOffset": len(s.data), "preprocessId": s.preprocessID, "finalLogIds": s.finalLogIDs}
	if !f.oldGateway {
		v["finalizeOutcome"] = nil
		if s.finalizeOutcome != "" {
			v["finalizeOutcome"] = s.finalizeOutcome
		}
	}
	return v
}

func (f *fakeLiveServer) config(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	body := map[string]any{"enabled": true, "allowed": f.allowed}
	if f.stream != nil {
		body["stream"] = f.stream
	}
	f.mu.Unlock()
	writeTestJSON(w, 200, body)
}

func pop(script *[]fakeLiveAnswer) *fakeLiveAnswer {
	if len(*script) == 0 {
		return nil
	}
	a := (*script)[0]
	*script = (*script)[1:]
	return &a
}

func answer(w http.ResponseWriter, a *fakeLiveAnswer) {
	for k, v := range a.header {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

func (f *fakeLiveServer) newToken(s *fakeLiveSession) {
	s.tokens++
	s.token = fmt.Sprintf("ingest.%s.%d.signature", s.id, s.tokens)
}

func (f *fakeLiveServer) create(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req liveCreateRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.creates = append(f.creates, req)
	if f.onCreate != nil {
		f.onCreate()
	}
	if a := pop(&f.createScript); a != nil {
		answer(w, a)
		return
	}
	for _, id := range f.order {
		s := f.sessions[id]
		if s.deviceID == req.DeviceID && liveStatusAcceptsChunks(s.status) {
			f.newToken(s)
			writeTestJSON(w, 200, map[string]any{"sessionId": s.id, "ingestToken": s.token, "viewerUrl": "https://site/live/" + s.id,
				"expiresAt": f.now().Add(6 * time.Hour).UTC().Format(time.RFC3339), "resumed": true, "session": f.view(s)})
			return
		}
	}
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", len(f.order)+1)
	s := &fakeLiveSession{id: id, deviceID: req.DeviceID, server: req.ServerName, start: req.StartOffset, status: "ACTIVE", source: "live"}
	f.newToken(s)
	f.sessions[id] = s
	f.order = append(f.order, id)
	writeTestJSON(w, 201, map[string]any{"sessionId": id, "ingestToken": s.token, "viewerUrl": "https://site/live/" + id,
		"expiresAt": f.now().Add(6 * time.Hour).UTC().Format(time.RFC3339), "resumed": false, "session": f.view(s)})
}

func (f *fakeLiveServer) token(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessions[r.PathValue("id")]
	if s == nil {
		writeTestJSON(w, 404, map[string]any{"code": "SESSION_NOT_FOUND"})
		return
	}
	if !liveStatusAcceptsChunks(s.status) {
		writeTestJSON(w, 410, map[string]any{"code": "SESSION_ENDED", "status": s.status})
		return
	}
	f.newToken(s)
	writeTestJSON(w, 200, map[string]any{"sessionId": s.id, "ingestToken": s.token, "expiresAt": f.now().Add(6 * time.Hour).UTC().Format(time.RFC3339)})
}

func (f *fakeLiveServer) end(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body struct {
		Reason string `json:"reason"`
		Force  bool   `json:"force"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.ends = append(f.ends, fakeLiveEnd{id: r.PathValue("id"), reason: body.Reason, force: body.Force})
	if f.endStatus != 0 {
		writeTestJSON(w, f.endStatus, map[string]any{"code": "TEST"})
		return
	}
	s := f.sessions[r.PathValue("id")]
	if s == nil {
		writeTestJSON(w, 404, map[string]any{"code": "SESSION_NOT_FOUND"})
		return
	}
	if liveStatusAcceptsChunks(s.status) {
		s.status = "ENDING"
	}
	writeTestJSON(w, 200, map[string]any{"session": f.view(s)})
}

func (f *fakeLiveServer) status(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := pop(&f.statusScript); a != nil {
		answer(w, a)
		return
	}
	s := f.sessions[r.PathValue("id")]
	if s == nil {
		writeTestJSON(w, 404, map[string]any{"code": "SESSION_NOT_FOUND"})
		return
	}
	v := f.view(s)
	if s.gone {
		v["status"] = "ABANDONED"
	}
	writeTestJSON(w, 200, map[string]any{"session": v, "source": s.source, "gone": s.gone})
}

func (f *fakeLiveServer) authIngest(w http.ResponseWriter, r *http.Request) *fakeLiveSession {
	if r.Header.Get("X-API-Token") != "" {
		f.apiTokenOnIngest = true
	}
	s := f.sessions[r.PathValue("id")]
	if s == nil {
		writeTestJSON(w, 404, map[string]any{"code": "SESSION_NOT_FOUND"})
		return nil
	}
	if r.Header.Get("X-Live-Token") != s.token {
		writeTestJSON(w, 401, map[string]any{"code": "BAD_TOKEN"})
		return nil
	}
	if !liveStatusAcceptsChunks(s.status) {
		writeTestJSON(w, 410, map[string]any{"code": "SESSION_ENDED", "status": s.status})
		return nil
	}
	return s
}

func (f *fakeLiveServer) ingest(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["ingest"]++
	length, _ := strconv.ParseInt(r.Header.Get("X-Byte-Length"), 10, 64)
	f.ingestRaw = append(f.ingestRaw, int(length))
	body, _ := io.ReadAll(r.Body)
	if a := pop(&f.ingestScript); a != nil {
		if s := f.sessions[r.PathValue("id")]; s != nil && a.sessionStatus != "" {
			s.status = a.sessionStatus
		}
		answer(w, a)
		return
	}
	s := f.authIngest(w, r)
	if s == nil {
		return
	}
	offset, err := strconv.ParseInt(r.Header.Get("X-Byte-Offset"), 10, 64)
	if err != nil || length <= 0 {
		writeTestJSON(w, 400, map[string]any{"code": "BAD_HEADERS"})
		return
	}
	acked := int64(len(s.data))
	switch {
	case offset+length <= acked:
		writeTestJSON(w, 200, map[string]any{"ackedOffset": acked, "status": s.status})
		return
	case offset != acked:
		code := "OFFSET_GAP"
		if offset < acked {
			code = "OFFSET_OVERLAP"
		}
		writeTestJSON(w, 409, map[string]any{"code": code, "expected": acked})
		return
	}
	raw, code := decodeLikeServer(body, length)
	if code != "" {
		writeTestJSON(w, 400, map[string]any{"code": code})
		return
	}
	s.data = append(s.data, raw...)
	if s.status == "PAUSED" {
		s.status = "ACTIVE"
	}
	writeTestJSON(w, 200, map[string]any{"ackedOffset": len(s.data), "status": s.status})
}

func (f *fakeLiveServer) heartbeat(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["heartbeat"]++
	if a := pop(&f.hbScript); a != nil {
		answer(w, a)
		return
	}
	s := f.authIngest(w, r)
	if s == nil {
		return
	}
	writeTestJSON(w, 200, map[string]any{"ackedOffset": len(s.data), "status": s.status})
}

func (f *fakeLiveServer) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeLiveServer) session(i int) *fakeLiveSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.order) {
		return nil
	}
	return f.sessions[f.order[i]]
}

func (f *fakeLiveServer) set(i int, fn func(s *fakeLiveSession)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.sessions[f.order[i]])
}

// --- harness ---

type liveTestClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *liveTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *liveTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type liveTestEvent struct {
	name string
	data any
}

type liveHarness struct {
	t        *testing.T
	srv      *fakeLiveServer
	ts       *httptest.Server
	clock    *liveTestClock
	app      *App
	c        *liveController
	hooks    liveHooks
	logPath  string
	logDir   string
	cfgDir   string
	mu       sync.Mutex
	wow      bool
	events   []liveTestEvent
	monitors []int
	lineNo   int
}

func newLiveHarness(t *testing.T, server string) *liveHarness {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("AppData", cfg)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("HOME", cfg)
	h := &liveHarness{t: t, clock: &liveTestClock{t: time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)}, wow: true, cfgDir: cfg}
	h.srv, h.ts = newFakeLiveServer(t, h.clock.Now)
	h.logDir = t.TempDir()
	h.logPath = filepath.Join(h.logDir, combatLogFileName)
	h.write(h.lines(200)) // old history: never streamed
	h.app = &App{apiBaseURL: h.ts.URL, viewLogURL: "https://site", pendingPolls: map[int]bool{}, configPath: filepath.Join(cfg, "config.json"),
		config:        Config{LogDirectory: h.logDir, DefaultServer: server, ApiToken: h.srv.apiToken, DeviceID: "device-1", LiveLoggingEnabled: true},
		sessionLoaded: true} // never read the developer machine's stored login
	if h.app.liveStatePath() == "" {
		t.Skip("no config dir")
	}
	h.newController()
	return h
}

// newController builds a controller on the app's files (a fresh one = an app restart).
func (h *liveHarness) newController() {
	hooks := h.app.liveHooks()
	hooks.wowRunning = func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.wow }
	hooks.emit = func(name string, data any) {
		h.mu.Lock()
		h.events = append(h.events, liveTestEvent{name, data})
		h.mu.Unlock()
	}
	hooks.showWindow = nil
	hooks.monitorJob = func(id int, _ string, _ []Instance) { h.monitors = append(h.monitors, id) }
	hooks.notifyFinal = nil
	h.hooks = hooks
	api := newLiveAPI(h.ts.URL, h.app.authToken, h.clock.Now)
	if h.c != nil {
		h.c.log.Close()
	}
	h.c = newLiveController(hooks, api, h.clock.Now, newLiveLogger(filepath.Join(h.cfgDir, "livelog"), h.clock.Now))
	c := h.c
	h.t.Cleanup(func() { c.log.Close() })
	h.c.bo.rand = func() float64 { return 0.5 } // no jitter
	h.c.log.redact(h.srv.apiToken)
	h.c.load()
	h.app.liveMu.Lock()
	h.app.live = h.c
	h.app.liveMu.Unlock()
}

func (h *liveHarness) setWow(v bool) { h.mu.Lock(); h.wow = v; h.mu.Unlock() }

// lines returns n unique combat log lines.
func (h *liveHarness) lines(n int) []byte {
	var b strings.Builder
	for i := 0; i < n; i++ {
		h.lineNo++
		k := h.lineNo
		fmt.Fprintf(&b, "12/7 20:%02d:%02d.%03d  SPELL_DAMAGE,0x0E00000000%06d,\"Player%d\",0x514,0xF130008F14000%03d,\"Boss\",0xa48,42,\"Spell\",0x1,%d,0,1,0,0,0,nil,nil,nil\n",
			(k/60)%60, k%60, k%1000, k, k%7, k%1000, 1000+k)
	}
	return []byte(b.String())
}

func (h *liveHarness) write(b []byte) {
	f, err := os.OpenFile(h.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		h.t.Fatal(err)
	}
}

// gameWrite appends one normal client write (>= 48 KiB of whole lines).
func (h *liveHarness) gameWrite() {
	var b []byte
	for len(b) < liveClientWriteMinBytes+1024 {
		b = append(b, h.lines(50)...)
	}
	h.write(b)
}

// flushWrite appends a logout flush (< 48 KiB).
func (h *liveHarness) flushWrite() { h.write(h.lines(20)) }

func (h *liveHarness) fileBytes() []byte {
	b, err := os.ReadFile(h.logPath)
	if err != nil {
		h.t.Fatal(err)
	}
	return b
}

func (h *liveHarness) tick() {
	h.clock.Advance(livePollEvery)
	h.c.observe()
	h.c.step(context.Background())
}

func (h *liveHarness) ticks(n int) {
	for i := 0; i < n; i++ {
		h.tick()
	}
}

// until ticks until cond holds (at most max of fake time).
func (h *liveHarness) until(cond func() bool, max time.Duration) {
	h.t.Helper()
	for i := 0; i < int(max/livePollEvery); i++ {
		if cond() {
			return
		}
		h.tick()
	}
	if !cond() {
		h.t.Fatal("condition not reached")
	}
}

// run ticks for d of fake time.
func (h *liveHarness) run(d time.Duration) { h.ticks(int(d / livePollEvery)) }

// start brings a session up: the watcher samples the file, a game write arrives, and it streams.
func (h *liveHarness) start() *fakeLiveSession {
	h.t.Helper()
	h.ticks(4)
	h.gameWrite()
	h.ticks(4)
	s := h.srv.session(len(h.srv.order) - 1)
	if s == nil || h.c.phase != livePhaseStreaming {
		h.t.Fatalf("no session streaming (phase %s, creates %d)", h.c.phase, len(h.srv.creates))
	}
	return s
}

func (h *liveHarness) eventNames() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, e := range h.events {
		out = append(out, e.name)
	}
	return out
}

func (h *liveHarness) countEvents(name string) int {
	n := 0
	for _, e := range h.eventNames() {
		if e == name {
			n++
		}
	}
	return n
}

func (h *liveHarness) event(name string) (any, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.events) - 1; i >= 0; i-- {
		if h.events[i].name == name {
			return h.events[i].data, true
		}
	}
	return nil, false
}

// assertStored checks the session holds exactly file[start:start+len(data)] and that it is whole lines.
func (h *liveHarness) assertStored(s *fakeLiveSession, wantEnd int64) {
	h.t.Helper()
	file := h.fileBytes()
	h.srv.mu.Lock()
	start, data := s.start, append([]byte(nil), s.data...)
	h.srv.mu.Unlock()
	if start+int64(len(data)) != wantEnd {
		h.t.Fatalf("session %s holds [%d,%d), want end %d", s.id, start, start+int64(len(data)), wantEnd)
	}
	if string(file[start:wantEnd]) != string(data) {
		h.t.Fatalf("session %s bytes differ from the log", s.id)
	}
}

func (h *liveHarness) establishTail() TailState {
	h.t.Helper()
	lines, _, size, mod, err := readTailFingerprint(h.logPath, tailFingerprintLineCount)
	if err != nil {
		h.t.Fatal(err)
	}
	st := TailState{TailFingerprint: lines, LastByteOffset: size, SourceFileSize: size, SourceFileMtimeUnix: mod, BaselineEstablishedAt: "2026-12-01T00:00:00Z"}
	if err := h.app.saveTailState(st); err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *liveHarness) liveLog() string {
	b, _ := os.ReadFile(filepath.Join(h.cfgDir, "livelog", liveLogFileBase+".log"))
	return string(b)
}

// --- tests ---

func TestLiveSession_happyPathFlushFinalizeAndHandoff(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	tail := h.establishTail()
	s := h.start()
	if s.start != tail.LastByteOffset {
		t.Fatalf("session started at %d, want the auto-upload tail %d", s.start, tail.LastByteOffset)
	}
	if !h.app.liveBlocksAutoUpload() {
		t.Fatal("auto-upload must wait while live is streaming")
	}
	for i := 0; i < 3; i++ {
		h.gameWrite()
		h.run(6 * time.Second)
	}
	h.assertStored(s, int64(len(h.fileBytes())))
	if st, ok, err := loadLiveStateFile(h.hooks.statePath); !ok || err != nil || st.SessionID != s.id || st.AckedOffset != int64(len(s.data)) {
		t.Fatalf("live-state.json not saved after the ack: %+v %v %v", st, ok, err)
	}

	// Logout: a write < 48 KiB marks the tail complete and ends the session (CLIENT_FLUSH).
	h.flushWrite()
	flushEnd := int64(len(h.fileBytes()))
	h.run(2 * time.Second)
	if len(h.srv.ends) != 1 || h.srv.ends[0].reason != "CLIENT_FLUSH" || h.srv.ends[0].force {
		t.Fatalf("ends = %+v", h.srv.ends)
	}
	h.assertStored(s, flushEnd)
	if _, ok, _ := loadLiveStateFile(h.hooks.statePath); ok {
		t.Fatal("live-state.json must be removed after the end")
	}
	if !h.app.liveBlocksAutoUpload() {
		t.Fatal("auto-upload must wait while the session finalizes")
	}

	// The game closes and writes nothing; bytes after the session must stay for auto-upload.
	h.setWow(false)
	h.run(6 * time.Second)
	h.gameWrite()
	h.run(time.Second)
	if len(h.srv.order) != 1 {
		t.Fatalf("no new session without Wow.exe, got %d", len(h.srv.order))
	}

	h.srv.set(0, func(s *fakeLiveSession) { s.status, s.preprocessID, s.finalizeOutcome = "FINALIZING", 77, "QUEUED" })
	h.run(20 * time.Second)
	if len(h.monitors) != 1 || h.monitors[0] != 77 {
		t.Fatalf("job monitor for QUEUED preprocess: %v", h.monitors)
	}
	h.srv.set(0, func(s *fakeLiveSession) { s.status, s.finalLogIDs = "FINALIZED", []int{501} })
	h.run(20 * time.Second)
	if h.app.liveBlocksAutoUpload() {
		t.Fatal("guard must release after FINALIZED")
	}
	got, _ := h.app.loadTailState()
	if got.LastByteOffset != flushEnd {
		t.Fatalf("tail at %d, want the session end %d (bytes after it stay pending)", got.LastByteOffset, flushEnd)
	}
	if d, ok := h.event("live_handoff_done"); !ok || d.(map[string]interface{})["outcome"] != "final" {
		t.Fatalf("live_handoff_done: %v", d)
	}
	if h.srv.apiTokenOnIngest {
		t.Fatal("the account token must never be sent to ingest")
	}
	logText := h.liveLog()
	if !strings.Contains(logText, "[session="+s.id+"]") || strings.Contains(logText, s.token) || strings.Contains(logText, h.srv.apiToken) {
		t.Fatalf("live log must name the session and never hold a token:\n%s", logText)
	}
}

func TestLiveSession_409ResumesFromExpected(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	firstEnd := s.start + int64(len(s.data))
	h.gameWrite()
	h.run(6 * time.Second)
	// The server lost the second chunk (e.g. restored from an older copy): it now holds only the first.
	h.srv.set(0, func(s *fakeLiveSession) { s.data = s.data[:firstEnd-s.start] })
	h.gameWrite()
	h.run(12 * time.Second)
	h.assertStored(s, int64(len(h.fileBytes())))
}

func TestLiveSession_5xxBacksOffThenResends(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	h.srv.ingestScript = []fakeLiveAnswer{{status: 503, body: `{"code":"BUSY"}`, header: map[string]string{"Retry-After": "4"}}}
	h.gameWrite()
	before := h.srv.count("ingest")
	h.until(func() bool { return h.srv.count("ingest") > before }, 10*time.Second) // the 503
	before = h.srv.count("ingest")
	h.run(3500 * time.Millisecond)
	if h.srv.count("ingest") != before {
		t.Fatal("resent before Retry-After passed")
	}
	h.run(time.Second)
	h.assertStored(s, int64(len(h.fileBytes())))
	if h.c.phase != livePhaseStreaming {
		t.Fatalf("phase %s", h.c.phase)
	}
}

func TestLiveSession_liveDisabledFallsBack(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.establishTail()
	tailBefore, _ := h.app.loadTailState()
	h.start()
	h.srv.ingestScript = []fakeLiveAnswer{{status: 410, body: `{"code":"LIVE_DISABLED"}`, sessionStatus: "ENDING"}}
	h.gameWrite()
	h.run(6 * time.Second)
	if h.c.phase != livePhaseIdle || len(h.c.handoffs) != 1 {
		t.Fatalf("phase %s handoffs %d", h.c.phase, len(h.c.handoffs))
	}
	if st := h.c.status(); st.State != "fallback" {
		t.Fatalf("state %q", st.State)
	}
	h.gameWrite()
	h.run(10 * time.Second)
	if len(h.srv.creates) != 1 {
		t.Fatal("no new session after LIVE_DISABLED")
	}
	// The server's finalize failed: the tail stays where it was, so auto-upload sends everything.
	h.srv.set(0, func(s *fakeLiveSession) { s.status = "FAILED" })
	h.run(20 * time.Second)
	if h.app.liveBlocksAutoUpload() {
		t.Fatal("guard must release after the handoff")
	}
	if got, _ := h.app.loadTailState(); got.LastByteOffset != tailBefore.LastByteOffset {
		t.Fatalf("tail moved to %d after a failed live session", got.LastByteOffset)
	}
}

func TestLiveSession_sessionEndedStartsNewSession(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s1 := h.start()
	// The server finalized it meanwhile (6 h paused): the next chunk answers 410 SESSION_ENDED.
	h.srv.set(0, func(s *fakeLiveSession) { s.status = "FINALIZING" })
	h.gameWrite()
	h.run(12 * time.Second)
	s2 := h.srv.session(1)
	if s2 == nil {
		t.Fatal("no new session after SESSION_ENDED")
	}
	if s2.start != s1.start+int64(len(s1.data)) {
		t.Fatalf("new session starts at %d, old one ended at %d", s2.start, s1.start+int64(len(s1.data)))
	}
	h.assertStored(s2, int64(len(h.fileBytes())))
	if len(h.c.handoffs) != 1 || h.c.handoffs[0].SessionID != s1.id {
		t.Fatalf("handoffs %+v", h.c.handoffs)
	}
}

func TestLiveSession_bodyTooLargeSendsSmallerChunk(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	for i := 0; i < 4; i++ {
		h.gameWrite() // ~200 KB: half of it is above the 64 KiB floor
	}
	h.srv.ingestScript = []fakeLiveAnswer{{status: 413, body: `{"code":"BODY_TOO_LARGE"}`}}
	h.run(6 * time.Second)
	h.run(12 * time.Second)
	h.assertStored(s, int64(len(h.fileBytes())))
	raw := h.srv.ingestRaw
	var refused int
	for i := range raw {
		if i > 0 && raw[i-1] > 2*liveClientWriteMinBytes {
			refused = raw[i-1]
			if raw[i] > refused/2 {
				t.Fatalf("after 413 BODY_TOO_LARGE sent %d bytes (refused %d)", raw[i], refused)
			}
			return
		}
	}
	t.Fatalf("no refused chunk seen: %v", raw)
}

func TestLiveSession_sessionTooLargeRollsOver(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s1 := h.start()
	h.srv.ingestScript = []fakeLiveAnswer{{status: 413, body: `{"code":"SESSION_TOO_LARGE"}`, sessionStatus: "ENDING"}}
	h.gameWrite()
	h.run(12 * time.Second)
	s2 := h.srv.session(1)
	if s2 == nil || s2.start != s1.start+int64(len(s1.data)) {
		t.Fatalf("rollover session: %+v", s2)
	}
	h.assertStored(s2, int64(len(h.fileBytes())))
}

func TestLiveSession_diskLowBacksOffThenFallsBack(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	for i := 0; i < 200; i++ {
		h.srv.ingestScript = append(h.srv.ingestScript, fakeLiveAnswer{status: 507, body: `{"code":"DISK_LOW"}`})
	}
	h.gameWrite()
	h.run(5 * time.Minute)
	if h.c.phase != livePhaseStreaming || len(h.srv.ends) != 0 {
		t.Fatalf("507 must back off, not end, before 10 min (phase %s)", h.c.phase)
	}
	if n := h.srv.count("ingest"); n > 40 {
		t.Fatalf("%d ingest calls in 5 min: no backoff", n)
	}
	h.run(6 * time.Minute)
	if len(h.srv.ends) != 1 || h.srv.ends[0].id != s.id || h.srv.ends[0].reason != "USER_END" {
		t.Fatalf("ends %+v", h.srv.ends)
	}
	if st := h.c.status(); st.State != "fallback" {
		t.Fatalf("state %q", st.State)
	}
}

func TestLiveSession_replacedFileStartsNewSession(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.start()
	h.gameWrite()
	h.run(6 * time.Second)
	// WoW restarted with a fresh log: shorter, different content.
	if err := os.WriteFile(h.logPath, h.lines(30), 0644); err != nil {
		t.Fatal(err)
	}
	h.run(2 * time.Second)
	if len(h.srv.ends) != 1 || h.srv.ends[0].reason != "FILE_REPLACED" {
		t.Fatalf("ends %+v", h.srv.ends)
	}
	h.gameWrite()
	h.run(8 * time.Second)
	s2 := h.srv.session(1)
	if s2 == nil || s2.start != 0 {
		t.Fatalf("new session for the new file: %+v", s2)
	}
	h.assertStored(s2, int64(len(h.fileBytes())))
	if h.c.handoffs[0].EndOffset != -1 {
		t.Fatalf("the replaced session's end is unknown in the new file, got %d", h.c.handoffs[0].EndOffset)
	}
}

func TestLiveSession_restartResumesSameSession(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	saved, err := os.ReadFile(h.hooks.statePath)
	if err != nil {
		t.Fatal(err)
	}
	h.gameWrite()
	h.run(6 * time.Second)
	// Crash after the server acked but before the state was saved: restore the older state file.
	if err := os.WriteFile(h.hooks.statePath, saved, 0600); err != nil {
		t.Fatal(err)
	}
	h.gameWrite() // the game keeps writing while the app is closed
	h.newController()
	if !h.app.liveBlocksAutoUpload() {
		t.Fatal("guard must hold from load, before the resume check")
	}
	h.run(8 * time.Second)
	if len(h.srv.order) != 1 || len(h.srv.creates) != 1 {
		t.Fatalf("restart must resume, not create (sessions %d)", len(h.srv.order))
	}
	h.assertStored(s, int64(len(h.fileBytes())))
	if h.srv.count("status") == 0 {
		t.Fatal("resume must ask the server (status, contact=1)")
	}
}

func TestLiveSession_pausedAfter30MinWithoutGrowth(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.start()
	h.run(29 * time.Minute)
	if st := h.c.status(); st.State != "live" {
		t.Fatalf("state %q before 30 min", st.State)
	}
	h.run(2 * time.Minute)
	if st := h.c.status(); st.State != "paused" {
		t.Fatalf("state %q after 30 min without growth", st.State)
	}
	if h.srv.count("heartbeat") < 25 {
		t.Fatalf("heartbeats while paused: %d", h.srv.count("heartbeat"))
	}
	// New lines resume the session.
	h.gameWrite()
	h.run(time.Second)
	if st := h.c.status(); st.State != "live" {
		t.Fatalf("state %q after new lines", st.State)
	}
}

func TestLiveSession_nonWotLKRealmNeverStarts(t *testing.T) {
	for _, realm := range []string{"Tauri_Evermoon", "Whitemane_Gilneas"} {
		t.Run(realm, func(t *testing.T) {
			h := newLiveHarness(t, realm)
			h.ticks(4)
			h.gameWrite()
			h.run(time.Minute)
			if len(h.srv.creates) != 0 || h.srv.count("config") != 0 || h.app.liveBlocksAutoUpload() {
				t.Fatalf("live v1 is WotLK only (LL-D12): creates %d", len(h.srv.creates))
			}
			if st := h.c.status(); st.State != "unavailable" {
				t.Fatalf("state %q", st.State)
			}
		})
	}
}

func TestLiveSession_endWithWarning(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	h.gameWrite()
	res, err := h.app.EndLiveSession(false)
	if err != nil || !res.NeedsConfirm || res.Ended || res.Warning == "" {
		t.Fatalf("End without the logout write must warn first: %+v %v", res, err)
	}
	h.run(time.Second)
	if len(h.srv.ends) != 0 {
		t.Fatal("ended without confirmation")
	}
	if res, err := h.app.EndLiveSession(true); err != nil || !res.Ended {
		t.Fatalf("%+v %v", res, err)
	}
	h.run(time.Second)
	if len(h.srv.ends) != 1 || h.srv.ends[0].reason != "USER_END" || !h.srv.ends[0].force {
		t.Fatalf("ends %+v", h.srv.ends)
	}
	h.assertStored(s, int64(len(h.fileBytes()))) // what was on disk went first
	// The logout write after End starts no new session (it goes through the normal upload).
	h.flushWrite()
	h.gameWrite()
	h.run(10 * time.Second)
	if len(h.srv.order) != 1 {
		t.Fatal("a new session started after the user's End")
	}
}

func TestLiveSession_heartbeatEvery60s(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.start()
	h.run(59 * time.Second)
	if n := h.srv.count("heartbeat"); n != 0 {
		t.Fatalf("heartbeat before 60 s: %d", n)
	}
	h.srv.hbScript = []fakeLiveAnswer{{status: 503, body: `{"code":"RECOVERING"}`}}
	h.run(2 * time.Second)
	if n := h.srv.count("heartbeat"); n != 1 {
		t.Fatalf("heartbeats %d", n)
	}
	if h.c.phase != livePhaseStreaming {
		t.Fatal("a failed heartbeat must not end the session")
	}
	h.run(61 * time.Second)
	if n := h.srv.count("heartbeat"); n != 2 {
		t.Fatalf("heartbeats %d after a retry interval", n)
	}
	// Chunks count as contact: no heartbeat while data flows.
	before := h.srv.count("heartbeat")
	for i := 0; i < 12; i++ {
		h.gameWrite()
		h.run(10 * time.Second)
	}
	if n := h.srv.count("heartbeat"); n != before {
		t.Fatalf("heartbeats while chunks flow: %d", n-before)
	}
}

func TestLiveSession_tokenRenewedOn401(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	h.srv.set(0, func(s *fakeLiveSession) { h.srv.newToken(s) }) // the client's token is now stale
	h.gameWrite()
	h.run(8 * time.Second)
	if h.srv.count("token") != 1 {
		t.Fatalf("token renewals %d", h.srv.count("token"))
	}
	h.assertStored(s, int64(len(h.fileBytes())))
	if strings.Contains(h.liveLog(), s.token) {
		t.Fatal("renewed token in the live log")
	}
}

func TestLiveSession_awaitingSelectionOpensPicker(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	h.flushWrite()
	h.run(2 * time.Second)
	h.srv.set(0, func(s *fakeLiveSession) {
		s.status, s.preprocessID, s.finalizeOutcome = "AWAITING_SELECTION", 88, "AWAITING_SELECTION"
	})
	h.run(20 * time.Second)
	d, ok := h.event("live_instances_ready")
	if !ok {
		t.Fatalf("no picker event: %v", h.eventNames())
	}
	if _, ok := h.event("auto_upload_instances_ready"); ok {
		t.Fatal("the live picker must not use the auto-upload picker's event (its cancel resets auto-upload)")
	}
	m := d.(map[string]interface{})
	if m["preprocessId"] != 88 || m["sessionId"] != s.id || m["stagingPath"] != liveSelectionMarker+s.id {
		t.Fatalf("picker event %+v", m)
	}
	st := h.c.status()
	if st.State != "awaiting_selection" || !h.app.liveBlocksAutoUpload() || st.GuardReason == "" || !st.CanStopWaiting {
		t.Fatalf("status %+v", st)
	}
	// Cancel leaves it awaiting; Reopen shows it again.
	h.app.CancelLiveSelection(s.id)
	h.run(2 * time.Minute)
	if n := h.countEvents("live_instances_ready"); n != 1 {
		t.Fatalf("picker shown %d times without a reopen", n)
	}
	if err := h.app.ReopenLiveSelection(); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if n := h.countEvents("live_instances_ready"); n != 2 {
		t.Fatalf("picker not shown again on ReopenLiveSelection (%d)", n)
	}
	// An app restart shows it again too.
	h.newController()
	h.ticks(2)
	if n := h.countEvents("live_instances_ready"); n != 3 {
		t.Fatalf("picker not shown again after a restart (%d)", n)
	}
	// The pick comes back through EnqueueLiveSelection (or the marker): the fake gateway refuses it.
	if _, err := h.app.EnqueueLiveSelection(s.id, 88, []Instance{{Name: "Icecrown Citadel"}}); err == nil {
		t.Fatal("expected the fake enqueue refusal")
	}
	if _, err := h.app.EnqueueAutoUploadJobs(88, []Instance{{Name: "Icecrown Citadel"}}, h.logPath, liveSelectionMarker+s.id); err == nil {
		t.Fatal("expected the fake enqueue refusal")
	}
	if h.srv.count("enqueue") != 2 {
		t.Fatal("picks not sent to enqueue-jobs")
	}
	h.c.selectionQueued(s.id)
	h.run(time.Minute)
	if !h.c.handoffs[0].Picked || !h.c.handoffs[0].MonitorStarted {
		t.Fatal("queued pick not noted on the handoff")
	}
	if err := h.app.ReopenLiveSelection(); err != nil {
		t.Fatal(err)
	}
	h.run(2 * time.Minute)
	if n := h.countEvents("live_instances_ready"); n != 3 {
		t.Fatalf("picker shown again after the pick (%d)", n)
	}
	if st := h.c.status(); st.State != "finalizing" {
		t.Fatalf("state %q after the pick", st.State)
	}
}

func TestLiveSession_createConflictOtherRealmEndsItFirst(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	other := "00000000-0000-4000-8000-000000000099"
	h.srv.sessions[other] = &fakeLiveSession{id: other, deviceID: "device-1", server: "Warmane_Lordaeron", status: "ACTIVE", source: "live"}
	h.srv.order = append(h.srv.order, other)
	h.srv.createScript = []fakeLiveAnswer{{status: 409, body: `{"code":"DEVICE_HAS_SESSION","sessionId":"` + other + `"}`}}
	h.ticks(4)
	h.gameWrite()
	h.run(5 * time.Second)
	if len(h.srv.ends) != 1 || h.srv.ends[0].id != other {
		t.Fatalf("the other realm's session must be ended first: %+v", h.srv.ends)
	}
	if h.c.phase != livePhaseStreaming || len(h.srv.creates) != 2 {
		t.Fatalf("phase %s creates %d", h.c.phase, len(h.srv.creates))
	}
}

func TestLiveSession_notAllowedNeverCreates(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.srv.allowed = false
	h.ticks(4)
	h.gameWrite()
	h.run(time.Minute)
	if len(h.srv.creates) != 0 || h.app.liveBlocksAutoUpload() {
		t.Fatal("an account off the allowlist must not start a session or block auto-upload")
	}
	if st := h.c.status(); st.State != "unavailable" {
		t.Fatalf("state %q", st.State)
	}
}

func TestLiveSession_oldStateVersionIsEnded(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.establishTail()
	tailBefore, _ := h.app.loadTailState()
	id := "00000000-0000-4000-8000-000000000042"
	h.srv.sessions[id] = &fakeLiveSession{id: id, deviceID: "device-1", status: "ACTIVE", source: "live"}
	h.srv.order = append(h.srv.order, id)
	if err := os.WriteFile(h.hooks.statePath, []byte(`{"version":99,"sessionId":"`+id+`","ingestToken":"old-token-value"}`), 0600); err != nil {
		t.Fatal(err)
	}
	h.newController()
	h.run(time.Second)
	if len(h.srv.ends) != 1 || h.srv.ends[0].id != id || h.srv.ends[0].reason != "USER_END" {
		t.Fatalf("ends %+v", h.srv.ends)
	}
	if _, err := os.Stat(h.hooks.statePath); !os.IsNotExist(err) {
		t.Fatal("old state file must be removed")
	}
	h.srv.set(0, func(s *fakeLiveSession) { s.status = "FINALIZED" })
	h.run(20 * time.Second)
	if got, _ := h.app.loadTailState(); got.LastByteOffset != tailBefore.LastByteOffset {
		t.Fatal("tail must not move for a session read by another app version")
	}
}

// --- auto-upload guard and flag off ---

func TestLiveGuard_holdsAutoUploadWhileLive(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.establishTail()
	h.app.config.AutoUploadEnabled = true
	h.start()
	h.app.evaluateAutoUploadCycle(h.logPath)
	if st := h.app.GetAutoUploadWatcherStatus(); st.Status != "live" {
		t.Fatalf("watcher status %q", st.Status)
	}
	if err := h.app.prepareAutoUploadStaging(h.logPath); err != errNoCombatLogDelta {
		t.Fatalf("staging must not run while live: %v", err)
	}
	if h.app.autoUploadWatcher.lastStagingAt != (time.Time{}) {
		t.Fatal("a staging file was written")
	}
}

func TestLiveFlagOff_nothingChanges(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("AppData", cfg)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("HOME", cfg)
	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer ts.Close()
	app := &App{apiBaseURL: ts.URL, pendingPolls: map[int]bool{}, configPath: filepath.Join(cfg, "config.json"),
		config: Config{LogDirectory: t.TempDir(), DefaultServer: "Warmane_Icecrown", ApiToken: "tok"}}

	app.startLiveLogging()
	if app.live != nil {
		t.Fatal("live logging must not start with the flag off and no live files")
	}
	if app.liveBlocksAutoUpload() {
		t.Fatal("guard must be off")
	}
	if st := app.GetLiveStatus(); st.State != "off" || st.Enabled {
		t.Fatalf("status %+v", st)
	}
	// Auto-upload paths behave as before: disabled → paused; staging runs its normal checks.
	app.evaluateAutoUploadCycle(combatLogPath(app.config.LogDirectory))
	if st := app.GetAutoUploadWatcherStatus(); st.Status != "paused" {
		t.Fatalf("watcher status %q", st.Status)
	}
	if err := app.prepareAutoUploadStaging(combatLogPath(app.config.LogDirectory)); err == nil || err == errNoCombatLogDelta {
		t.Fatalf("staging must run its own checks (missing log), got %v", err)
	}
	// The config file of a user who never turned live logging on does not gain the field.
	if err := app.saveConfig(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(app.configPath)
	if strings.Contains(string(data), "liveLogging") {
		t.Fatalf("config gained a live field: %s", data)
	}
	if requests != 0 {
		t.Fatalf("%d requests with live logging off", requests)
	}
	if _, err := os.Stat(liveLogDir()); err == nil {
		t.Fatal("live log folder created with the flag off")
	}
	// A pick from the normal auto-upload picker is not routed to live.
	if _, ok := liveSelectionSession(`C:\staging\wow-logs-combatlog.txt`); ok {
		t.Fatal("normal staging path read as a live pick")
	}
}

func TestLiveFlagOff_finishesLeftoverHandoff(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.start()
	h.flushWrite()
	h.run(2 * time.Second)
	h.app.config.LiveLoggingEnabled = false
	h.app.live = nil
	h.app.startLiveLogging() // real goroutines: a leftover handoff runs the loop with the flag off
	defer h.app.stopLiveLogging()
	if h.app.live == nil || !h.app.liveBlocksAutoUpload() {
		t.Fatal("a leftover handoff must keep the guard and the loop until it resolves")
	}
}

// --- diagnostics log ---

func TestLiveLogger_rotatesKeepsFilesAndCapsTotal(t *testing.T) {
	dir := t.TempDir()
	clock := &liveTestClock{t: time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)}
	l := newLiveLogger(dir, clock.Now)
	l.rotateAt, l.maxTotal = 1000, 3500
	l.redact("ingest.secret.token.value")
	for i := 0; i < 100; i++ {
		l.Logf("INFO", "sess-1", "chunk %d token=%s", i, "ingest.secret.token.value")
	}
	l.Close()
	entries, _ := os.ReadDir(dir)
	var total int64
	rotated := 0
	for _, e := range entries {
		info, _ := e.Info()
		total += info.Size()
		data, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if strings.Contains(string(data), "ingest.secret.token.value") {
			t.Fatalf("%s holds the token", e.Name())
		}
		if e.Name() != liveLogFileBase+".log" {
			rotated++
			if !liveLogRotatedRE.MatchString(e.Name()) {
				t.Fatalf("unexpected file %s", e.Name())
			}
		}
	}
	if rotated < 2 {
		t.Fatalf("rotated files %d", rotated)
	}
	if total > 3500 {
		t.Fatalf("folder %d bytes over the cap (rotated + current)", total)
	}
	data, _ := os.ReadFile(filepath.Join(dir, liveLogFileBase+".log"))
	if !strings.Contains(string(data), "[session=sess-1]") || !strings.Contains(string(data), "2026-12-07T20:00:00Z") {
		t.Fatalf("line format: %s", data)
	}
	var nilLogger *liveLogger
	nilLogger.Logf("INFO", "", "no file") // a nil logger writes nothing
}

// --- review round 1 (2026-12-07) ---

func (h *liveHarness) setEnabled(v bool) {
	h.app.configMu.Lock()
	h.app.config.LiveLoggingEnabled = v
	h.app.configMu.Unlock()
}

func (h *liveHarness) endsFor(id string) []fakeLiveEnd {
	h.srv.mu.Lock()
	defer h.srv.mu.Unlock()
	var out []fakeLiveEnd
	for _, e := range h.srv.ends {
		if e.id == id {
			out = append(out, e)
		}
	}
	return out
}

func TestLiveFlagOff_toggledOffDuringCreateEndsNewSession(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.srv.onCreate = func() { h.setEnabled(false) } // the user turns it off while create is in flight
	h.ticks(4)
	h.gameWrite()
	h.run(5 * time.Second)
	s := h.srv.session(0)
	if s == nil {
		t.Fatal("create not sent")
	}
	if e := h.endsFor(s.id); len(e) != 1 || e[0].reason != "USER_END" {
		t.Fatalf("the new session must be ended at once: %+v", e)
	}
	if h.srv.count("ingest") != 0 || h.c.phase != livePhaseIdle {
		t.Fatalf("streamed with the flag off (ingest %d, phase %s)", h.srv.count("ingest"), h.c.phase)
	}
	h.gameWrite()
	h.run(10 * time.Second)
	if len(h.srv.creates) != 1 {
		t.Fatal("a new session started with the flag off")
	}
}

func TestLiveFlagOff_toggledOffWhileStreamingEndsAfterCatchUp(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	h.gameWrite()
	if err := h.app.SetLiveLoggingEnabled(false); err != nil {
		t.Fatal(err)
	}
	h.run(2 * time.Second)
	if e := h.endsFor(s.id); len(e) != 1 || e[0].reason != "USER_END" || e[0].force {
		t.Fatalf("ends %+v", e)
	}
	h.assertStored(s, int64(len(h.fileBytes()))) // what was on disk went first
}

func TestLiveFlagOff_toggledOffDuringResumeEndsIt(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	for i := 0; i < 50; i++ {
		h.srv.statusScript = append(h.srv.statusScript, fakeLiveAnswer{status: 503, body: `{"code":"RECOVERING"}`})
	}
	h.newController() // restart: the resume check keeps failing
	h.run(3 * time.Second)
	if h.c.phase != livePhaseResume || h.srv.count("status") == 0 {
		t.Fatalf("phase %s status calls %d", h.c.phase, h.srv.count("status"))
	}
	ingest := h.srv.count("ingest")
	h.setEnabled(false)
	h.run(time.Second)
	if e := h.endsFor(s.id); len(e) != 1 || e[0].reason != "USER_END" {
		t.Fatalf("a resuming session must be ended when the flag goes off: %+v", e)
	}
	if h.srv.count("ingest") != ingest {
		t.Fatal("streamed after the flag went off")
	}
}

func TestLiveFlagOff_atStartWithStateFileEndsSessionAndFinishesHandoff(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.establishTail()
	s := h.start()
	h.gameWrite()
	h.run(6 * time.Second)
	sessionEnd := s.start + int64(len(s.data))
	h.gameWrite() // written while the app was closed
	h.setEnabled(false)
	status, ingest := h.srv.count("status"), h.srv.count("ingest")
	h.newController() // app start with the flag off and live-state.json on disk
	h.run(time.Second)
	if e := h.endsFor(s.id); len(e) != 1 || e[0].reason != "USER_END" {
		t.Fatalf("ends %+v", e)
	}
	if h.srv.count("ingest") != ingest || strings.Contains(h.liveLog(), "resume: ") || !strings.Contains(h.liveLog(), "instead of resuming") {
		t.Fatalf("flag off at start must end the session, not resume or stream it (status calls %d, then the handoff polls)", h.srv.count("status")-status)
	}
	if !h.app.liveBlocksAutoUpload() {
		t.Fatal("the ended session's report is still awaited")
	}
	h.srv.set(0, func(s *fakeLiveSession) { s.status, s.finalLogIDs = "FINALIZED", []int{9} })
	h.run(20 * time.Second)
	if h.app.liveBlocksAutoUpload() {
		t.Fatal("guard must release after FINALIZED")
	}
	if got, _ := h.app.loadTailState(); got.LastByteOffset != sessionEnd {
		t.Fatalf("tail %d, want the session end %d (later bytes upload normally)", got.LastByteOffset, sessionEnd)
	}
}

func TestLiveSession_html404WithoutCodeBacksOffThenFallsBack(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	for i := 0; i < liveNotFoundMax; i++ {
		h.srv.ingestScript = append(h.srv.ingestScript, fakeLiveAnswer{status: 404, body: `<html><body>Not Found</body></html>`})
	}
	status := h.srv.count("status")
	h.gameWrite()
	before := h.srv.count("ingest")
	h.until(func() bool { return h.srv.count("ingest") > before }, 10*time.Second)
	first := h.srv.count("ingest")
	h.ticks(2)
	if h.srv.count("ingest") != first {
		t.Fatal("an HTML 404 must back off, not resend at once")
	}
	h.until(func() bool { return len(h.endsFor(s.id)) > 0 }, 5*time.Minute)
	if got := h.srv.count("ingest") - before; got != liveNotFoundMax {
		t.Fatalf("fell back after %d 404s, want %d", got, liveNotFoundMax)
	}
	if h.srv.count("status") != status {
		t.Fatal("a 404 without live_service's code must not be read as the session being unknown")
	}
	h.run(time.Second)
	if st := h.c.status(); st.State != "fallback" {
		t.Fatalf("state %q", st.State)
	}
}

func TestLiveSession_sessionNotFoundButOpenResumesWithBackoff(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s := h.start()
	h.srv.ingestScript = []fakeLiveAnswer{
		{status: 404, body: `{"code":"SESSION_NOT_FOUND"}`},
		{status: 404, body: `{"code":"SESSION_NOT_FOUND"}`},
	}
	h.gameWrite()
	before := h.srv.count("ingest")
	h.until(func() bool { return h.srv.count("ingest") > before }, 10*time.Second)
	first := h.srv.count("ingest")
	h.ticks(2)
	if h.srv.count("ingest") != first {
		t.Fatal("still open after a 404: must wait before resending (no tight loop)")
	}
	h.run(30 * time.Second)
	h.assertStored(s, int64(len(h.fileBytes())))
	if h.c.phase != livePhaseStreaming || len(h.srv.ends) != 0 {
		t.Fatalf("phase %s ends %+v", h.c.phase, h.srv.ends)
	}
}

func TestLiveSession_stopWaitingReleasesGuardWithoutMovingTail(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	tail := h.establishTail()
	s := h.start()
	h.flushWrite()
	h.run(2 * time.Second)
	h.srv.set(0, func(s *fakeLiveSession) { s.status, s.preprocessID = "FINALIZING", 5 })
	h.run(20 * time.Second)
	st := h.c.status()
	if !h.app.liveBlocksAutoUpload() || st.GuardReason == "" || !st.CanStopWaiting {
		t.Fatalf("status %+v", st)
	}
	if err := h.app.StopLiveWaiting(); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if h.app.liveBlocksAutoUpload() || h.c.status().GuardReason != "" {
		t.Fatal("Stop waiting must release the auto-upload guard")
	}
	if got, _ := h.app.loadTailState(); got.LastByteOffset != tail.LastByteOffset {
		t.Fatal("Stop waiting must leave the tail (the normal upload sends the session's bytes)")
	}
	d, _ := h.event("live_handoff_done")
	if m := d.(map[string]interface{}); m["sessionId"] != s.id || m["outcome"] != "fallback" || m["lastError"] != "USER_STOPPED_WAITING" {
		t.Fatalf("live_handoff_done %+v", m)
	}
}

func TestLiveSession_stopWaitingWhileEndCannotGetThrough(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.start()
	h.srv.endStatus = 503
	if res, err := h.app.EndLiveSession(true); err != nil || !res.Ended {
		t.Fatalf("%+v %v", res, err)
	}
	h.run(10 * time.Second)
	if h.c.phase != livePhaseEnding {
		t.Fatalf("phase %s", h.c.phase)
	}
	if !h.c.status().CanStopWaiting {
		t.Fatal("ending must offer Stop waiting")
	}
	if err := h.app.StopLiveWaiting(); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if h.c.phase != livePhaseIdle || h.app.liveBlocksAutoUpload() {
		t.Fatalf("phase %s blocking %v", h.c.phase, h.app.liveBlocksAutoUpload())
	}
	if _, ok, _ := loadLiveStateFile(h.hooks.statePath); ok {
		t.Fatal("live-state.json must go with the ending session")
	}
}

func TestLiveSession_unreachableForADayFallsBack(t *testing.T) {
	t.Run("handoff", func(t *testing.T) {
		h := newLiveHarness(t, "Warmane_Icecrown")
		tail := h.establishTail()
		h.start()
		h.flushWrite()
		h.run(2 * time.Second)
		h.srv.down = true
		h.run(2 * time.Minute)
		if !h.app.liveBlocksAutoUpload() || h.c.handoffs[0].UnreachableSince == "" {
			t.Fatal("unreachable handoff must still wait at first")
		}
		h.clock.Advance(liveUnreachableGiveUp)
		h.run(2 * time.Minute)
		if h.app.liveBlocksAutoUpload() {
			t.Fatal("guard must release after a day without the server")
		}
		if got, _ := h.app.loadTailState(); got.LastByteOffset != tail.LastByteOffset {
			t.Fatal("tail must stay after an unreachable handoff")
		}
	})
	t.Run("streaming", func(t *testing.T) {
		h := newLiveHarness(t, "Warmane_Icecrown")
		h.start()
		h.srv.down = true
		h.gameWrite()
		h.run(2 * time.Minute)
		if h.c.phase != livePhaseStreaming {
			t.Fatalf("phase %s: retries first", h.c.phase)
		}
		h.clock.Advance(liveUnreachableGiveUp)
		h.run(time.Second)
		if h.c.phase != livePhaseIdle || h.app.liveBlocksAutoUpload() {
			t.Fatalf("phase %s blocking %v", h.c.phase, h.app.liveBlocksAutoUpload())
		}
		if st := h.c.status(); st.State != "fallback" {
			t.Fatalf("state %q", st.State)
		}
	})
}

func TestLiveHandoff_finalizeOutcomeOrdering(t *testing.T) {
	end := func(t *testing.T, oldGateway bool) *liveHarness {
		h := newLiveHarness(t, "Warmane_Icecrown")
		h.srv.oldGateway = oldGateway
		h.start()
		h.flushWrite()
		h.run(2 * time.Second)
		return h
	}
	t.Run("queued starts the monitor, no picker", func(t *testing.T) {
		h := end(t, false)
		h.srv.set(0, func(s *fakeLiveSession) { s.status, s.preprocessID, s.finalizeOutcome = "FINALIZING", 41, "QUEUED" })
		h.run(20 * time.Second)
		if len(h.monitors) != 1 || h.monitors[0] != 41 || h.countEvents("live_instances_ready") != 0 {
			t.Fatalf("monitors %v picker %d", h.monitors, h.countEvents("live_instances_ready"))
		}
	})
	t.Run("null outcome: no inference on a new gateway", func(t *testing.T) {
		h := end(t, false)
		h.srv.set(0, func(s *fakeLiveSession) { s.status, s.preprocessID = "FINALIZING", 42 })
		h.run(5 * time.Minute)
		if len(h.monitors) != 0 {
			t.Fatalf("monitor started without QUEUED: %v", h.monitors)
		}
	})
	t.Run("a running monitor never hides the picker", func(t *testing.T) {
		h := end(t, false)
		h.srv.set(0, func(s *fakeLiveSession) { s.status, s.preprocessID, s.finalizeOutcome = "FINALIZING", 43, "QUEUED" })
		h.run(20 * time.Second)
		h.srv.set(0, func(s *fakeLiveSession) { s.status, s.finalizeOutcome = "AWAITING_SELECTION", "AWAITING_SELECTION" })
		h.run(2 * time.Minute)
		if len(h.monitors) != 1 || h.countEvents("live_instances_ready") != 1 {
			t.Fatalf("monitors %v picker %d", h.monitors, h.countEvents("live_instances_ready"))
		}
	})
	t.Run("old gateway infers queued only after the gap", func(t *testing.T) {
		h := end(t, true)
		h.srv.set(0, func(s *fakeLiveSession) { s.status, s.preprocessID = "FINALIZING", 44 })
		h.run(liveQueuedInferGap - 20*time.Second)
		if len(h.monitors) != 0 {
			t.Fatalf("inferred QUEUED before %s: %v", liveQueuedInferGap, h.monitors)
		}
		h.run(40 * time.Second)
		if len(h.monitors) != 1 || h.monitors[0] != 44 {
			t.Fatalf("monitors %v", h.monitors)
		}
	})
	t.Run("old gateway awaiting selection still opens the picker", func(t *testing.T) {
		h := end(t, true)
		h.srv.set(0, func(s *fakeLiveSession) { s.status, s.preprocessID = "FINALIZING", 45 })
		h.run(30 * time.Second)
		h.srv.set(0, func(s *fakeLiveSession) { s.status = "AWAITING_SELECTION" })
		h.run(2 * time.Minute)
		if len(h.monitors) != 0 || h.countEvents("live_instances_ready") != 1 {
			t.Fatalf("monitors %v picker %d", h.monitors, h.countEvents("live_instances_ready"))
		}
	})
}

func TestLiveSession_startPrefersLaterOfSessionEndAndTail(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	s1 := h.start()
	h.flushWrite()
	h.run(2 * time.Second)
	end1 := s1.start + int64(len(s1.data))
	// A manual upload sent more of the file while the game was closed: the tail is past session 1.
	h.setWow(false)
	h.run(6 * time.Second)
	h.gameWrite()
	h.run(time.Second)
	tail := h.establishTail()
	if tail.LastByteOffset <= end1 {
		t.Fatal("test setup: tail must be past the first session")
	}
	h.setWow(true)
	h.gameWrite()
	h.run(8 * time.Second)
	s2 := h.srv.session(1)
	if s2 == nil || s2.start != tail.LastByteOffset {
		t.Fatalf("second session %+v, want start at the later tail %d (session 1 ended at %d)", s2, tail.LastByteOffset, end1)
	}
}

func TestLiveHandoff_tailNotEndingAtItsFingerprintIsNotMoved(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.establishTail()
	h.start()
	h.flushWrite()
	h.run(2 * time.Second)
	// The tail state now describes another file: same offset, a fingerprint this log does not have.
	st, _ := h.app.loadTailState()
	st.TailFingerprint = []string{"1/1 00:00:00.000  SOMETHING_ELSE,from,another,file"}
	if err := h.app.saveTailState(st); err != nil {
		t.Fatal(err)
	}
	h.srv.set(0, func(s *fakeLiveSession) { s.status, s.finalLogIDs = "FINALIZED", []int{1} })
	h.run(20 * time.Second)
	if h.app.liveBlocksAutoUpload() {
		t.Fatal("handoff not resolved")
	}
	if got, _ := h.app.loadTailState(); got.LastByteOffset != st.LastByteOffset {
		t.Fatalf("tail moved to %d although its fingerprint does not end at %d", got.LastByteOffset, st.LastByteOffset)
	}
}

func TestLiveLog_neverHoldsTokensAndChunkLinesOnlyWithDebug(t *testing.T) {
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug=%v", debug), func(t *testing.T) {
			h := newLiveHarness(t, "Warmane_Icecrown")
			h.app.config.LiveDebugLog = debug
			s := h.start()
			first := s.token
			h.srv.set(0, func(s *fakeLiveSession) { h.srv.newToken(s) }) // a 401 renews the token
			h.gameWrite()
			h.run(8 * time.Second)
			h.run(70 * time.Second) // a heartbeat
			h.c.logf("WARN", s.id, "error text quoting tokens %s %s %s", h.srv.apiToken, first, s.token)
			h.c.log.Close()
			text := h.liveLog()
			for _, secret := range []string{h.srv.apiToken, first, s.token} {
				if strings.Contains(text, secret) {
					t.Fatalf("live log holds a token %q", secret)
				}
			}
			if !strings.Contains(text, "[redacted]") || !strings.Contains(text, "ingest token renewed") {
				t.Fatalf("state lines missing:\n%s", text)
			}
			if got := strings.Contains(text, "chunk seq"); got != debug {
				t.Fatalf("per-chunk lines present=%v with LiveDebugLog=%v", got, debug)
			}
		})
	}
}

func TestLiveLoop_offThenOnAgainKeepsARunningController(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	c := h.c
	c.running.Store(true)
	h.setEnabled(false)
	if !c.exitIfIdleAndOff() || c.isRunning() {
		t.Fatal("flag off with nothing pending: the loop exits and is no longer running")
	}
	if err := h.app.SetLiveLoggingEnabled(true); err != nil {
		t.Fatal(err)
	}
	defer h.app.stopLiveLogging()
	if h.app.live == c || h.app.live == nil || !h.app.live.isRunning() {
		t.Fatal("turning live logging on after the old loop exited must start a new one")
	}
	h.setEnabled(true)
	c2 := h.app.live
	if c2.exitIfIdleAndOff() {
		t.Fatal("with the flag on the loop keeps running")
	}
}

func TestLiveStatusViewerURL(t *testing.T) {
	if got := liveStatusViewerURL(LiveStatus{}); got != "" {
		t.Fatalf("empty status: got %q", got)
	}
	h := []LiveHandoffStatus{{SessionID: "a", ViewerURL: "https://x/live/a"}, {SessionID: "b", ViewerURL: "https://x/live/b"}}
	if got := liveStatusViewerURL(LiveStatus{Handoffs: h}); got != "https://x/live/b" {
		t.Fatalf("handoff only: got %q", got)
	}
	if got := liveStatusViewerURL(LiveStatus{ViewerURL: "https://x/live/c", Handoffs: h}); got != "https://x/live/c" {
		t.Fatalf("open session wins: got %q", got)
	}
}

func TestLiveSession_createRefusalMessages(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		// The gateway names the other PC's session; it must never be ended from here.
		{"user has session", 409, `{"code":"USER_HAS_SESSION","sessionId":"11111111-1111-4111-8111-111111111111"}`, liveMsgUserHasSession},
		{"rate limited", 429, `{"code":"RATE_LIMITED"}`, liveMsgRateLimited},
		{"at capacity", 503, `{"code":"AT_CAPACITY"}`, liveMsgAtCapacity},
		{"another account on this PC is unchanged", 409, `{"code":"DEVICE_HAS_SESSION"}`, "Another account has a live session open on this PC."},
		{"other 503 stays busy", 503, `{"code":"RECOVERING"}`, "Live logging is busy — retrying."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newLiveHarness(t, "Warmane_Icecrown")
			h.srv.createScript = []fakeLiveAnswer{{status: tc.status, body: tc.body}}
			h.ticks(4)
			h.gameWrite()
			h.run(5 * time.Second)
			st := h.c.status()
			if st.State != "unavailable" || st.Detail != tc.want {
				t.Fatalf("state %q detail %q, want unavailable %q", st.State, st.Detail, tc.want)
			}
		})
	}
}

// --- Twitch notice (GET /config stream) and "End the other session and start here" (2026-12-09) ---

func TestLiveStreamNotice_parsesConfigField(t *testing.T) {
	cases := []struct {
		name string
		body string
		want *LiveStreamInfo
	}{
		{"older server without the field: no notice", `{"enabled":true,"allowed":true}`, nil},
		{"null", `{"enabled":true,"allowed":true,"stream":null}`, nil},
		{"ok", `{"enabled":true,"allowed":true,"stream":{"status":"ok","channel":"owner_name","profileUrl":"https://wow-logs.co.in/user/inno"}}`,
			&LiveStreamInfo{Status: "ok", Channel: "owner_name", ProfileURL: "https://wow-logs.co.in/user/inno"}},
		{"missing", `{"enabled":true,"allowed":true,"stream":{"status":"missing","profileUrl":"https://wow-logs.co.in/user/7"}}`,
			&LiveStreamInfo{Status: "missing", ProfileURL: "https://wow-logs.co.in/user/7"}},
		{"invalid", `{"enabled":true,"allowed":true,"stream":{"status":"invalid","profileUrl":"https://wow-logs.co.in/user/7"}}`,
			&LiveStreamInfo{Status: "invalid", ProfileURL: "https://wow-logs.co.in/user/7"}},
		{"unknown status: no notice", `{"enabled":true,"allowed":true,"stream":{"status":"later","profileUrl":"https://x/user/7"}}`, nil},
		{"non-http link is dropped, notice kept", `{"enabled":true,"allowed":true,"stream":{"status":"missing","profileUrl":"javascript:alert(1)"}}`,
			&LiveStreamInfo{Status: "missing"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer ts.Close()
			api := newLiveAPI(ts.URL, func() string { return "tok" }, time.Now)
			cfg, err := api.Config(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got := liveStreamNotice(cfg.Stream)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLiveStream_statusCarriesNoticeAndRefreshes(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.srv.stream = map[string]any{"status": "missing", "profileUrl": "https://site/user/7"}
	h.start()
	h.tick()
	if st := h.c.status(); st.Stream == nil || st.Stream.Status != "missing" || st.Stream.ProfileURL != "https://site/user/7" {
		t.Fatalf("stream %+v", st.Stream)
	}
	// The player fixes the name on the site; the Live screen opening re-reads it (no restart).
	h.srv.mu.Lock()
	h.srv.stream = map[string]any{"status": "ok", "channel": "owner_name", "profileUrl": "https://site/user/7"}
	h.srv.mu.Unlock()
	before := h.srv.count("config")
	got, err := h.app.RefreshLiveStream()
	if err != nil || got == nil || got.Status != "ok" || h.srv.count("config") != before+1 {
		t.Fatalf("refresh: %+v %v (config calls %d -> %d)", got, err, before, h.srv.count("config"))
	}
	h.tick()
	if st := h.c.status(); st.Stream == nil || st.Stream.Status != "ok" || st.Stream.Channel != "owner_name" {
		t.Fatalf("stream after refresh %+v", st.Stream)
	}
	if h.c.phase != livePhaseStreaming {
		t.Fatalf("the session must go on: phase %s", h.c.phase)
	}
}

func TestLiveStream_olderGatewayShowsNoNotice(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.start()
	h.tick()
	if st := h.c.status(); st.Stream != nil {
		t.Fatalf("no stream field must mean no notice: %+v", st.Stream)
	}
}

func TestLiveStream_refreshedWhenASessionStarts(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	h.c.setStream(&LiveStreamInfo{Status: "missing", ProfileURL: "https://site/user/7"}, h.clock.Now())
	// Config cached as eligible: startSession must still re-read the notice.
	h.c.eligible, h.c.eligibleUntil = true, h.clock.Now().Add(time.Hour)
	h.srv.stream = map[string]any{"status": "ok", "channel": "owner_name", "profileUrl": "https://site/user/7"}
	h.start()
	if h.srv.count("config") != 1 {
		t.Fatalf("config calls %d, want 1 (the start refresh)", h.srv.count("config"))
	}
	h.tick()
	if st := h.c.status(); st.Stream == nil || st.Stream.Status != "ok" {
		t.Fatalf("stream %+v", st.Stream)
	}
}

// otherPCSession puts this account's PAUSED session of another PC on the fake server and makes
// the next create answer USER_HAS_SESSION naming it.
func otherPCSession(h *liveHarness) string {
	other := "00000000-0000-4000-8000-000000000077"
	h.srv.sessions[other] = &fakeLiveSession{id: other, deviceID: "device-2", server: "Warmane_Icecrown", status: "PAUSED", source: "live"}
	h.srv.order = append(h.srv.order, other)
	h.srv.createScript = []fakeLiveAnswer{{status: 409, body: `{"code":"USER_HAS_SESSION","sessionId":"` + other + `"}`}}
	return other
}

func TestLiveOtherSession_endThenStartHere(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	other := otherPCSession(h)
	h.ticks(4)
	h.gameWrite()
	h.run(5 * time.Second)
	st := h.c.status()
	if st.State != "unavailable" || st.Detail != liveMsgUserHasSession || st.OtherSessionID != other {
		t.Fatalf("state %q detail %q other %q", st.State, st.Detail, st.OtherSessionID)
	}
	if len(h.srv.ends) != 0 || len(h.srv.creates) != 1 {
		t.Fatalf("the other PC's session must never be ended without the player: ends %+v creates %d", h.srv.ends, len(h.srv.creates))
	}
	// Only the session the refusal named is accepted.
	if err := h.app.EndOtherLiveSession("00000000-0000-4000-8000-000000000001"); err == nil || len(h.srv.ends) != 0 {
		t.Fatalf("another id must be refused: %v ends %+v", err, h.srv.ends)
	}
	if err := h.app.EndOtherLiveSession(other); err != nil {
		t.Fatal(err)
	}
	if len(h.srv.ends) != 1 || h.srv.ends[0] != (fakeLiveEnd{id: other, reason: liveEndReasonUser, force: true}) {
		t.Fatalf("ends %+v", h.srv.ends)
	}
	if s := h.srv.sessions[other]; s.status != "ENDING" {
		t.Fatalf("the other session is %s, want ENDING (finalized by the server)", s.status)
	}
	// Create is retried at once, not after the 5-minute USER_HAS_SESSION wait.
	h.ticks(2)
	if h.c.phase != livePhaseStreaming || len(h.srv.creates) != 2 {
		t.Fatalf("phase %s creates %d", h.c.phase, len(h.srv.creates))
	}
	if st := h.c.status(); st.OtherSessionID != "" || st.State != "live" {
		t.Fatalf("after start: state %q other %q", st.State, st.OtherSessionID)
	}
}

func TestLiveOtherSession_endFailsShowsMessageAndDoesNotRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"server error", 503, liveMsgOtherEndFailed + " (HTTP 503). Try again."},
		{"login refused", 401, liveMsgOtherEndFailed + " (HTTP 401). Try again."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLiveHarness(t, "Warmane_Icecrown")
			other := otherPCSession(h)
			h.ticks(4)
			h.gameWrite()
			h.run(5 * time.Second)
			h.srv.endStatus = tc.status
			err := h.app.EndOtherLiveSession(other)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			h.run(10 * time.Second)
			st := h.c.status()
			if len(h.srv.creates) != 1 || st.State != "unavailable" || st.OtherSessionID != other {
				t.Fatalf("no retry on failure: creates %d state %q other %q", len(h.srv.creates), st.State, st.OtherSessionID)
			}
		})
	}
}

func TestLiveOtherSession_alreadyGoneCountsAsEnded(t *testing.T) {
	h := newLiveHarness(t, "Warmane_Icecrown")
	other := otherPCSession(h)
	h.ticks(4)
	h.gameWrite()
	h.run(5 * time.Second)
	delete(h.srv.sessions, other) // the server no longer has it: end answers 404
	h.srv.order = h.srv.order[:len(h.srv.order)-1]
	if err := h.app.EndOtherLiveSession(other); err != nil {
		t.Fatal(err)
	}
	h.ticks(2)
	if h.c.phase != livePhaseStreaming {
		t.Fatalf("phase %s", h.c.phase)
	}
}

func TestLiveOtherSession_sameDeviceOtherRealmBranchUnchanged(t *testing.T) {
	// DEVICE_HAS_SESSION with an id (this PC, another realm) is still ended automatically and
	// never offers the other-PC button.
	h := newLiveHarness(t, "Warmane_Icecrown")
	other := "00000000-0000-4000-8000-000000000099"
	h.srv.sessions[other] = &fakeLiveSession{id: other, deviceID: "device-1", server: "Warmane_Lordaeron", status: "ACTIVE", source: "live"}
	h.srv.order = append(h.srv.order, other)
	h.srv.createScript = []fakeLiveAnswer{{status: 409, body: `{"code":"DEVICE_HAS_SESSION","sessionId":"` + other + `"}`}}
	h.ticks(4)
	h.gameWrite()
	h.tick()
	if st := h.c.status(); st.OtherSessionID != "" {
		t.Fatalf("other %q", st.OtherSessionID)
	}
	h.run(5 * time.Second)
	if len(h.srv.ends) != 1 || h.c.phase != livePhaseStreaming {
		t.Fatalf("ends %+v phase %s", h.srv.ends, h.c.phase)
	}
}
