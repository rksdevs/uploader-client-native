package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// Wails calls behind variables, so the controller's tests run without a window.
var (
	liveEventsEmit     = runtime.EventsEmit
	liveBrowserOpenURL = runtime.BrowserOpenURL
)

// Live logging session orchestrator (docs/live-logging-plan.md WP-U2; spec §5.1, §5.1a, LL-D11,
// LL-D16, LL-D17). Off by default (Config.LiveLoggingEnabled); with it off and no live files on
// disk nothing here runs and auto-upload behaves exactly as before.
//
// One controller per app, two goroutines while it runs:
//   - the sampler (observe, every 250 ms): stats the combat log and notes each growth step, so a
//     client flush (a write < 48 KiB, isClientFlush) is told apart from the game's 48 KiB blocks
//     even while a request is in flight; checks Wow.exe every 5 s;
//   - the loop (step, every 250 ms): starts, streams, resumes and ends sessions, and watches ended
//     sessions until their final report exists (the handoff).
// Every wait is a deadline compared with the injected clock, so tests drive step() with a fake one.
//
// Session life: idle → (Wow.exe running and the log grows) → create → streaming → ending (end
// POST) → handoff (status polls until FINALIZED/FAILED) → tail advanced to the session's end
// (advanceTailFingerprintToOffset), so auto-upload sends only what came after. While a session is
// open or any handoff is pending, auto-upload's cycle waits (liveBlocksAutoUpload).
//
// Fallback (LL-D11, spec §5.1a): when live cannot carry on, the session is ended (the server
// finalizes what it has) and handed off as usual; if that finalize fails or the session is gone,
// the tail state is left untouched, so auto-upload or a manual upload sends the bytes again.

const (
	livePollEvery        = 250 * time.Millisecond
	liveWowCheckEvery    = 5 * time.Second
	liveMinSendInterval  = 5 * time.Second // spec §5.1: at most one request per 5 s, except catch-up
	liveHeartbeatEvery   = 60 * time.Second
	livePausedAfter      = 30 * time.Minute
	liveTokenRenewMargin = 5 * time.Minute
	liveWowExitGrace     = 5 * time.Second // the logout write lands as the game closes
	liveDiskLowGiveUp    = 10 * time.Minute
	liveUserEndCatchUp   = 30 * time.Second
	liveHandoffPollFast  = 15 * time.Second
	liveHandoffPollSlow  = 60 * time.Second
	liveHandoffMaxAge    = 10 * 24 * time.Hour // > the server's 7-day selection + 48 h processing
	liveConfigRecheck    = 30 * time.Minute
	liveStartRetry       = time.Minute
	liveMaxStartBacklog  = 256 << 20 // never stream more than this from before the session
	liveMinBatchRawBytes = 64 << 10
	liveHandoffFileName  = "live-handoff.json"
	liveSelectionMarker  = "live-session:" // stagingPath of a live instance picker
	// Old gateways (no session.finalizeOutcome): FINALIZING with a preprocessId seen this long
	// apart reads as QUEUED (AWAITING_SELECTION shows within one poll of the preprocess).
	liveQueuedInferGap     = 2 * time.Minute
	liveUnreachableGiveUp  = 24 * time.Hour // server unreachable / login refused this long: fall back
	liveNotFoundMax        = 5              // consecutive ingest 404s before falling back
	liveEndReasonFlush     = "CLIENT_FLUSH"
	liveEndReasonWowExit   = "WOW_EXIT"
	liveEndReasonUser      = "USER_END"
	liveEndReasonReplaced  = "FILE_REPLACED"
	liveEndWarning         = "The last seconds of the raid may be missing until you log out of the game. End anyway?"
	liveFallbackDetailBase = "The rest of this raid uploads the normal way."
	// Create refusals the player can act on (shown as the "unavailable" detail).
	liveMsgUserHasSession = "You already have a live session running on another PC."
	liveMsgOtherEndFailed = "Could not end the other session"
	liveMsgRateLimited    = "Too many live sessions started in the last hour. Try again later; the raid uploads the normal way."
	liveMsgAtCapacity     = "Live logging is full right now; the raid uploads the normal way."
)

// liveNonWotLKRealms: live logging v1 is WotLK only (LL-D12). These realms never start a session;
// their clients' write sizes were also never measured, so the 48 KiB flush rule (from WotLK 3.3.5a
// clients, plan WP-U1 review) would not hold there either. A realm the uploader does not know is
// left to the gateway, which refuses realms live_service cannot read (400 → "unavailable").
var liveNonWotLKRealms = map[string]bool{
	"Whitemane_Gilneas": true, // Cataclysm
	"Tauri_Evermoon":    true, // Legion
}

func liveRealmSupported(server string) bool {
	server = strings.TrimSpace(server)
	return server != "" && !liveNonWotLKRealms[server]
}

type livePhase string

const (
	livePhaseIdle      livePhase = "idle"
	livePhaseResume    livePhase = "resume"
	livePhaseStreaming livePhase = "streaming"
	livePhaseEnding    livePhase = "ending"
)

// LiveStatus is what the UI shows (Wails event "live_status", GetLiveStatus).
type LiveStatus struct {
	Enabled bool `json:"enabled"`
	// State: off | idle | unavailable | live | paused | resuming | ending | finalizing |
	// awaiting_selection | fallback.
	State              string `json:"state"`
	Detail             string `json:"detail,omitempty"`
	SessionID          string `json:"sessionId,omitempty"`
	ViewerURL          string `json:"viewerUrl,omitempty"`
	Server             string `json:"server,omitempty"`
	ServerStatus       string `json:"serverStatus,omitempty"`
	StartedAt          string `json:"startedAt,omitempty"`
	BytesSent          int64  `json:"bytesSent"`
	BacklogBytes       int64  `json:"backlogBytes"`
	LastAckAt          string `json:"lastAckAt,omitempty"`
	LastGrowthAt       string `json:"lastGrowthAt,omitempty"`
	FlushSeen          bool   `json:"flushSeen"`
	WowRunning         bool   `json:"wowRunning"`
	FallbackAutoUpload bool   `json:"fallbackAutoUpload"`
	// GuardReason: why auto-upload waits (empty when it does not). CanStopWaiting: the UI may offer
	// "Stop waiting" (StopLiveWaiting): a session is ending or a report is still being built.
	GuardReason    string              `json:"guardReason,omitempty"`
	CanStopWaiting bool                `json:"canStopWaiting"`
	Handoffs       []LiveHandoffStatus `json:"handoffs,omitempty"`
	// Stream: the profile's Twitch notice from GET /live/config (nil = unknown, e.g. a gateway
	// older than the field: no notice). Logs broadcast either way.
	Stream *LiveStreamInfo `json:"stream,omitempty"`
	// OtherSessionID: create was refused with USER_HAS_SESSION naming this account's open session
	// on another PC; the UI offers "End the other session and start here" (EndOtherLiveSession).
	OtherSessionID string `json:"otherSessionId,omitempty"`
}

// LiveHandoffStatus is one ended session the uploader still watches.
type LiveHandoffStatus struct {
	SessionID    string `json:"sessionId"`
	ViewerURL    string `json:"viewerUrl,omitempty"`
	Status       string `json:"status"`
	EndReason    string `json:"endReason,omitempty"`
	PreprocessID int    `json:"preprocessId,omitempty"`
	FinalLogIDs  []int  `json:"finalLogIds,omitempty"`
	LastError    string `json:"lastError,omitempty"`
	// FinalizeOutcome: the server's QUEUED / AWAITING_SELECTION (empty = not decided yet).
	FinalizeOutcome string `json:"finalizeOutcome,omitempty"`
	// Picked: the player's raid pick was queued.
	Picked bool `json:"picked,omitempty"`
}

// LiveEndResult answers EndLiveSession.
type LiveEndResult struct {
	Ended        bool   `json:"ended"`
	NeedsConfirm bool   `json:"needsConfirm"`
	Warning      string `json:"warning,omitempty"`
}

// liveHandoff is an ended session watched until its final report exists (live-handoff.json).
type liveHandoff struct {
	SessionID string `json:"sessionId"`
	LogPath   string `json:"logPath"`
	Server    string `json:"server"`
	ViewerURL string `json:"viewerUrl,omitempty"`
	// StartOffset / EndOffset: the session's bytes in LogPath. EndOffset -1 = unknown (the file was
	// replaced): the tail state is never moved for it.
	StartOffset int64  `json:"startOffset"`
	EndOffset   int64  `json:"endOffset"`
	AnchorHash  string `json:"anchorHash,omitempty"` // 4 KiB before EndOffset, checked before moving the tail
	EndReason   string `json:"endReason"`
	EndedAt     string `json:"endedAt"`
	// EndPending: the end call never got through (login refused, session unknown); re-sent while
	// the server still reports the session open.
	EndPending     bool   `json:"endPending,omitempty"`
	Status         string `json:"status,omitempty"`
	PreprocessID   int    `json:"preprocessId,omitempty"`
	FinalLogIDs    []int  `json:"finalLogIds,omitempty"`
	LastError      string `json:"lastError,omitempty"`
	MonitorStarted bool   `json:"monitorStarted,omitempty"`
	// FinalizeOutcome: the server's session.finalizeOutcome (QUEUED / AWAITING_SELECTION).
	FinalizeOutcome string `json:"finalizeOutcome,omitempty"`
	// Picked: the player's raid pick was queued (the picker is not shown again for it).
	Picked bool `json:"picked,omitempty"`
	// UnreachableSince: first failed status poll in a row (network, 5xx, login refused); after
	// liveUnreachableGiveUp the handoff falls back so auto-upload is not held for days.
	UnreachableSince string `json:"unreachableSince,omitempty"`
	// Outcome: "" while watched; "final" (report built: move the tail) or "fallback" (no report
	// from live: leave the tail, the normal upload path sends the bytes).
	Outcome string `json:"outcome,omitempty"`

	nextPollAt    time.Time
	queuedFirstAt time.Time // old gateways: first FINALIZING + preprocessId poll
	prompted      bool      // the picker was shown in this app run (shown again after a restart)
}

// liveHooks is everything the controller needs from the app (tests replace them).
type liveHooks struct {
	enabled     func() bool
	debugLog    func() bool // Config.LiveDebugLog: per-chunk lines in the live log
	logPath     func() string
	server      func() string
	deviceID    func() string
	blockReason func() string // same server/folder/login checks as auto-upload
	wowRunning  func() bool
	siteBase    func() string
	statePath   string
	handoffPath string
	loadTail    func() (TailState, error)
	advanceTail func(logPath string, end int64) error
	emit        func(name string, data any)
	showWindow  func()
	monitorJob  func(preprocessID int, server string, instances []Instance)
	notifyFinal func(preprocessID int, logIDs []int)
}

// liveObservation is the sampler's view of the log and the game, read by the loop.
type liveObservation struct {
	path           string
	exists         bool
	sampled        bool
	size           int64
	lastGrowthAt   time.Time
	flushAt        time.Time
	flushSize      int64
	wowRunning     bool
	wowSeenRunning bool
	wowExitAt      time.Time
	lastWowCheck   time.Time
}

type liveEndRequest struct {
	reason string
	force  bool
}

type liveController struct {
	hooks liveHooks
	api   *liveAPI
	now   func() time.Time
	log   *liveLogger

	mu       sync.Mutex // obs, pub, endReq, selected, stopWait, reopen
	obs      liveObservation
	pub      LiveStatus
	pubAt    time.Time
	endReq   *liveEndRequest
	selected map[string]bool // sessions whose raid pick was queued (from the UI goroutine)
	stopWait bool            // StopLiveWaiting (UI goroutine), applied by the loop
	reopen   bool            // ReopenLiveSelection (UI goroutine), applied by the loop
	// stream: the last GET /config `stream` (replaced, never changed in place); streamAt: when.
	stream   *LiveStreamInfo
	streamAt time.Time
	// otherSession: the other PC's session named by the last USER_HAS_SESSION refusal (loop
	// writes); retryCreate: it was ended from here (EndOtherLiveSession), create again now.
	otherSession string
	retryCreate  bool
	blocking atomic.Bool
	running  atomic.Bool
	lifeMu   sync.Mutex // the loop's exit decision vs startLiveLogging's running check
	cancel   context.CancelFunc
	done     chan struct{}

	// Loop-owned below.
	phase        livePhase
	st           LiveState
	viewerURL    string
	cursor       int64 // source offset of the next byte to send
	retryAt      time.Time
	bo           *liveBackoff
	lastSendAt   time.Time
	lastAckAt    time.Time
	lastContact  time.Time
	lastHBTry    time.Time
	sessionStart time.Time
	serverStatus string
	batchLimit   int64
	lastFull     bool
	noLineAt     int64 // file size at which the last read found no complete line (-1 = none)
	badBodyRetry bool
	renewed401   bool
	diskLowSince time.Time
	endPending   *liveEndRequest
	endDeadline  time.Time
	endReason    string
	endForce     bool
	endUnknown   bool // ending a session whose bytes no longer match this file
	afterEnd     func()
	// unreachableSince: first failed call in a row to the gateway / live_service while a session is
	// open (network, 5xx, login refused); reset by any answer that lets the session go on.
	unreachableSince time.Time
	notFoundCount    int // consecutive ingest / heartbeat 404s

	handoffs []*liveHandoff

	watchPath      string
	baseSize       int64 // growth past this (with Wow.exe running) starts a session; -1 = not sampled yet
	hint           int64 // where the last session ended in watchPath (-1 = none)
	hintAnchor     string
	startAfter     time.Time
	waitWowRestart bool
	eligible       bool
	eligibleUntil  time.Time
	fallbackAuto   bool
	unavailable    string
	fallbackNote   string
}

func newLiveController(h liveHooks, api *liveAPI, now func() time.Time, logger *liveLogger) *liveController {
	c := &liveController{hooks: h, api: api, now: now, log: logger, phase: livePhaseIdle, bo: newLiveBackoff(),
		batchLimit: liveDefaultBatchRawBytes, noLineAt: -1, baseSize: -1, hint: -1}
	return c
}

// load reads live-state.json and live-handoff.json. Called before the loop starts, so the
// auto-upload guard holds from the first moment (startup starts auto-upload in parallel).
func (c *liveController) load() {
	c.loadHandoffs()
	st, ok, err := loadLiveStateFile(c.hooks.statePath)
	switch {
	case errors.Is(err, errLiveStateVersion):
		// Another app version's state (spec §5.1a #10): end that session, start clean; the tail
		// state is not moved (WP-U1 notes).
		c.logf("WARN", st.SessionID, "live state version %d is not readable by this app: ending that session", st.Version)
		c.st, c.endReason, c.endForce, c.endUnknown = st, liveEndReasonUser, true, true
		c.viewerURL = c.defaultViewerURL(st.SessionID)
		c.phase = livePhaseEnding
	case err != nil:
		c.logf("WARN", "", "live state unreadable, starting without it: %v", err)
		_ = removeLiveStateFile(c.hooks.statePath)
	case ok:
		c.st = st
		c.log.redact(st.IngestToken)
		c.viewerURL = c.defaultViewerURL(st.SessionID)
		c.phase = livePhaseResume
		c.logf("INFO", st.SessionID, "saved session found (start %d, ack %d): resume check", st.StartOffset, st.AckedOffset)
	}
	c.updateBlocking()
}

// hasWork: a session or a handoff exists, so the loop must run even with the flag off.
func (c *liveController) hasWork() bool {
	return c.phase != livePhaseIdle || len(c.handoffs) > 0
}

func (c *liveController) updateBlocking() { c.blocking.Store(c.hasWork()) }

// start runs the sampler and the loop until stop(), or until the flag is off with nothing left.
func (c *liveController) start() {
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.done = make(chan struct{})
	c.running.Store(true)
	go func() {
		t := time.NewTicker(livePollEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.observe()
			}
		}
	}()
	go func() {
		defer close(c.done)
		defer c.log.Close() // the loop owns the logger's end: never closed under a running loop
		defer c.running.Store(false)
		defer cancel()
		t := time.NewTicker(livePollEvery)
		defer t.Stop()
		c.logf("INFO", c.st.SessionID, "live logging started (enabled=%v)", c.hooks.enabled())
		for {
			select {
			case <-ctx.Done():
				c.logf("INFO", c.st.SessionID, "live logging stopped (app closing; an open session resumes at the next start)")
				return
			case <-t.C:
				c.step(ctx)
				if c.exitIfIdleAndOff() {
					c.logf("INFO", "", "live logging off and nothing pending: loop stopped")
					c.publish(c.now(), true)
					return
				}
			}
		}
	}()
}

// exitIfIdleAndOff decides the loop's exit with the flag off and nothing pending. running is
// cleared under lifeMu, the lock isRunning takes, so a toggle turned on meanwhile either keeps
// this loop (it sees enabled) or starts a new controller (it sees running false).
func (c *liveController) exitIfIdleAndOff() bool {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.hooks.enabled() || c.hasWork() {
		return false
	}
	c.running.Store(false)
	return true
}

func (c *liveController) isRunning() bool {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	return c.running.Load()
}

// stop ends the goroutines without ending the session (the next start resumes it, LL-D16). The
// loop closes the live log as it returns; after a timeout it is left to do so.
func (c *liveController) stop(wait time.Duration) {
	if c.cancel == nil {
		return
	}
	c.cancel()
	select {
	case <-c.done:
	case <-time.After(wait):
	}
}

// logf writes to the live log; DEBUG (per-chunk, heartbeat) lines only with Config.LiveDebugLog.
func (c *liveController) logf(level, sid, format string, args ...any) {
	if level == "DEBUG" && (c.hooks.debugLog == nil || !c.hooks.debugLog()) {
		return
	}
	c.log.Logf(level, sid, format, args...)
}

func (c *liveController) defaultViewerURL(id string) string {
	if id == "" || c.hooks.siteBase == nil {
		return ""
	}
	return strings.TrimRight(c.hooks.siteBase(), "/") + "/live/" + id
}

// --- sampler ---

// observe samples the log size and the game. Growth steps are kept here, apart from the loop,
// so a flush is seen even while the loop waits on the network (spec §5.1a: poll ≤ 250 ms).
func (c *liveController) observe() {
	now := c.now()
	c.mu.Lock()
	path := c.obs.path
	checkWow := c.obs.lastWowCheck.IsZero() || now.Sub(c.obs.lastWowCheck) >= liveWowCheckEvery
	c.mu.Unlock()
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	running := false
	if checkWow {
		running = c.hooks.wowRunning()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.obs.path != path {
		return
	}
	if err != nil {
		c.obs.exists, c.obs.size, c.obs.sampled = false, 0, true
	} else {
		size := info.Size()
		if c.obs.sampled && c.obs.exists {
			if growth := size - c.obs.size; growth > 0 {
				c.obs.lastGrowthAt = now
				if isClientFlush(growth) {
					c.obs.flushAt, c.obs.flushSize = now, size
				}
			}
		}
		c.obs.exists, c.obs.size, c.obs.sampled = true, size, true
	}
	if checkWow {
		c.obs.lastWowCheck = now
		if running {
			c.obs.wowSeenRunning = true
			c.obs.wowExitAt = time.Time{}
		} else if c.obs.wowRunning {
			c.obs.wowExitAt = now
		}
		c.obs.wowRunning = running
	}
}

func (c *liveController) observation() liveObservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.obs
}

// watch points the sampler at path (a new path starts unsampled).
func (c *liveController) watch(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.obs.path != path {
		c.obs = liveObservation{path: path, wowRunning: c.obs.wowRunning, wowSeenRunning: c.obs.wowSeenRunning, lastWowCheck: c.obs.lastWowCheck}
	}
}

// resetForSession forgets flushes and exits seen before the session began.
func (c *liveController) resetForSession(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.obs.flushAt, c.obs.flushSize = time.Time{}, 0
	c.obs.wowExitAt = time.Time{}
	c.obs.wowSeenRunning = c.obs.wowRunning
	c.obs.lastGrowthAt = now
}

// --- loop ---

func (c *liveController) step(ctx context.Context) {
	now := c.now()
	c.applyStopWaiting(now)
	c.pollHandoffs(ctx, now)
	if c.phase != livePhaseIdle && !c.unreachableSince.IsZero() && now.Sub(c.unreachableSince) >= liveUnreachableGiveUp {
		c.giveUpUnreachable(now)
	}
	switch c.phase {
	case livePhaseIdle:
		c.stepIdle(ctx, now)
	case livePhaseResume:
		c.stepResume(ctx, now)
	case livePhaseStreaming:
		c.stepStreaming(ctx, now)
	case livePhaseEnding:
		c.stepEnding(ctx, now)
	}
	c.updateBlocking()
	c.publish(c.now(), false)
}

func (c *liveController) takeEndRequest() *liveEndRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.endReq
	c.endReq = nil
	return r
}

// requestEnd is the user's End (or the toggle turned off). force skips the flush warning.
func (c *liveController) requestEnd(force bool) LiveEndResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pub.SessionID == "" || (c.pub.State != "live" && c.pub.State != "paused" && c.pub.State != "resuming") {
		return LiveEndResult{}
	}
	if !force && !c.pub.FlushSeen {
		return LiveEndResult{NeedsConfirm: true, Warning: liveEndWarning}
	}
	c.endReq = &liveEndRequest{reason: liveEndReasonUser, force: force}
	return LiveEndResult{Ended: true}
}

func (c *liveController) stepIdle(ctx context.Context, now time.Time) {
	if c.takeEndRequest() != nil {
		return // nothing open
	}
	if c.takeRetryCreate() {
		// The other PC's session was ended from here: create again at once (once; a new refusal
		// takes the usual path).
		c.startAfter, c.unavailable = time.Time{}, ""
	}
	if !c.hooks.enabled() {
		return
	}
	path := c.hooks.logPath()
	if path == "" {
		return
	}
	if c.watchPath != path {
		c.watchPath, c.baseSize, c.hint = path, -1, -1
		c.watch(path)
		return
	}
	obs := c.observation()
	if !obs.sampled || !obs.exists {
		return
	}
	switch {
	case c.baseSize < 0:
		c.baseSize = obs.size // watching starts here: never stream older history without a baseline
		c.logf("INFO", "", "watching %s from %d bytes", path, obs.size)
		return
	case obs.size < c.baseSize:
		c.baseSize, c.hint = 0, -1 // a new file: all of it is new
	}
	if c.waitWowRestart {
		if !obs.wowRunning {
			c.waitWowRestart = false
			c.baseSize = obs.size
		}
		return
	}
	if !obs.wowRunning || obs.size <= c.baseSize || now.Before(c.startAfter) {
		return
	}
	if reason := c.hooks.blockReason(); reason != "" {
		c.unavailable = reason
		return
	}
	if !liveRealmSupported(c.hooks.server()) {
		c.unavailable = "Live logging is available on WotLK realms only for now."
		return
	}
	if !c.checkEligible(ctx, now) {
		return
	}
	c.startSession(ctx, now, obs)
}

// markReachable / markUnreachable track how long the server has been out of reach while a
// session is open (liveUnreachableGiveUp).
func (c *liveController) markReachable() { c.unreachableSince = time.Time{} }

func (c *liveController) markUnreachable(now time.Time) {
	if c.unreachableSince.IsZero() {
		c.unreachableSince = now
	}
}

// giveUpUnreachable: the server has been unreachable (or refused this login) for a day while a
// session was open, resuming or ending. Hand it off as a fallback (tail untouched: the normal
// upload path sends its bytes) so auto-upload is not held any longer.
func (c *liveController) giveUpUnreachable(now time.Time) {
	c.logf("WARN", c.st.SessionID, "server unreachable since %s: giving the session up (normal upload sends it)", c.unreachableSince.UTC().Format(time.RFC3339))
	reason := ""
	if c.phase == livePhaseEnding {
		reason = c.endReason
	}
	h := c.newHandoff(now, reason)
	h.Outcome, h.LastError = "fallback", "UNREACHABLE"
	c.fallbackNote = "Live logging stopped: the server could not be reached for a day. " + liveFallbackDetailBase
	c.finishSession(now, h)
	c.waitWowRestart = true
}

// checkEligible asks the gateway whether this account may broadcast (LIVE_LOGGING_ALLOWED_USER_IDS
// via GET /live/config `allowed`). Also notes whether the auto-upload fallback works for the
// account (GET /auto-upload-verify: premium, or liveTester for allowlisted testers; never /me).
func (c *liveController) checkEligible(ctx context.Context, now time.Time) bool {
	if now.Before(c.eligibleUntil) {
		return c.eligible
	}
	cfg, err := c.api.Config(ctx)
	if err != nil {
		c.eligible, c.eligibleUntil = false, now.Add(liveStartRetry)
		c.unavailable = "Live logging server unreachable — retrying."
		c.logf("WARN", "", "live config check failed: %v", err)
		return false
	}
	c.setStream(cfg.Stream, now)
	c.eligible = cfg.Enabled && cfg.Allowed != nil && *cfg.Allowed
	c.eligibleUntil = now.Add(liveConfigRecheck)
	if !c.eligible {
		c.unavailable = "Live logging is not available for this account yet."
		c.logf("INFO", "", "live logging not available (enabled=%v allowed=%v)", cfg.Enabled, cfg.Allowed != nil && *cfg.Allowed)
		return false
	}
	c.unavailable = ""
	if premium, tester, err := c.api.AutoUploadVerify(ctx, c.hooks.deviceID()); err == nil {
		c.fallbackAuto = premium
		c.logf("INFO", "", "auto-upload fallback available=%v (tester=%v)", premium, tester)
	}
	return true
}

// chooseStart: where a new session begins (spec §5.1 "Start offset"): the later of where the
// previous session ended in this file and the auto-upload tail (a manual or auto upload may have
// sent bytes after that session), else where watching began; never more than liveMaxStartBacklog
// back. Aligned to a line start.
func (c *liveController) chooseStart(f *os.File, size int64) (int64, string) {
	start, how := c.baseSize, "watch start"
	found := false
	if c.hint >= 0 && c.hint <= size {
		if ok, _ := liveAnchorAt(f, c.hint, c.hintAnchor); ok {
			start, how, found = c.hint, "previous session end", true
		}
	}
	if tail, err := c.hooks.loadTail(); err == nil && tail.BaselineEstablishedAt != "" {
		if split, err := findTailSplitOffset(f.Name(), tail); err == nil && split.SplitOffset >= 0 && split.SplitOffset <= size {
			if !found || split.SplitOffset > start {
				start, how = split.SplitOffset, "auto-upload tail"
			}
		}
	}
	if start < 0 || start > size {
		start, how = min(max(c.baseSize, 0), size), "watch start"
	}
	if size-start > liveMaxStartBacklog {
		start, how = min(max(c.baseSize, 0), size), "watch start (backlog over the cap)"
	}
	aligned, err := alignLiveStartOffset(f, start)
	if errors.Is(err, errLiveNoLineStart) {
		if raw, _ := readChunkAt(f, start, 64<<10); raw != nil {
			if i := bytes.IndexByte(raw, '\n'); i >= 0 {
				return start + int64(i) + 1, how + " (next line)"
			}
		}
		return start, how
	}
	if err != nil {
		return start, how
	}
	return aligned, how
}

func (c *liveController) startSession(ctx context.Context, now time.Time, obs liveObservation) {
	path := c.watchPath
	f, err := os.Open(path)
	if err != nil {
		c.startAfter = now.Add(livePollEvery * 8)
		return
	}
	defer f.Close()
	size := obs.size
	if info, err := f.Stat(); err == nil {
		size = info.Size()
	}
	start, how := c.chooseStart(f, size)
	fp := liveSourceFingerprint(f, start)
	_, off := now.Zone()
	req := liveCreateRequest{ServerName: c.hooks.server(), DeviceID: c.hooks.deviceID(), SourceFingerprint: fp, StartOffset: start, UTCOffsetMinutes: off / 60}
	c.logf("INFO", "", "starting session at %d (%s) on %s, file %d bytes", start, how, req.ServerName, size)
	ans, err := c.api.Create(ctx, req)
	if err != nil {
		c.createFailed(ctx, now, err)
		return
	}
	c.log.redact(ans.IngestToken)
	st := LiveState{SessionID: ans.SessionID, IngestToken: ans.IngestToken, TokenExp: parseLiveExpiry(ans.ExpiresAt, now),
		StartOffset: start, Server: req.ServerName, Status: "ACTIVE", LogPath: path}
	ack := int64(0)
	if ans.Session != nil {
		if ans.Session.Status != "" {
			st.Status = ans.Session.Status
		}
		if ans.Resumed {
			// This device's open session (same account and realm): continue it where the server is
			// (WP-N2: startOffset + ackedOffset, which may be another position than the one sent).
			st.StartOffset, ack = ans.Session.StartOffset, ans.Session.AckedOffset
		}
	}
	c.viewerURL = ans.ViewerURL
	if c.viewerURL == "" {
		c.viewerURL = c.defaultViewerURL(st.SessionID)
	}
	c.st = st
	if ans.Resumed && !liveStatusAcceptsChunks(st.Status) {
		c.logf("WARN", st.SessionID, "create resumed a session that is %s: retrying shortly", st.Status)
		c.st = LiveState{}
		c.startAfter = now.Add(liveStartRetry)
		return
	}
	if err := c.st.recordLiveAck(f, ack); err != nil {
		// The server's position is not a line end in this file: the session read another file.
		c.logf("WARN", st.SessionID, "resumed session's position %d is not in this file (%v): ending it (FILE_REPLACED)", st.StartOffset+ack, err)
		c.st.AckedOffset = ack
		c.beginEnding(now, liveEndReasonReplaced, true, true)
		return
	}
	c.st.UpdatedAt = now.UTC().Format(time.RFC3339)
	c.saveState()
	c.logf("INFO", st.SessionID, "session %s (resumed=%v) start %d ack %d viewer %s", map[bool]string{true: "resumed", false: "created"}[ans.Resumed], ans.Resumed, c.st.StartOffset, ack, c.viewerURL)
	c.beginStreaming(now)
	if !c.streamFetchedAt().Equal(now) {
		// A session started: read the Twitch notice again (the profile may have changed since the
		// cached config). One GET; a failure keeps the last answer.
		_, _ = c.refreshStream(ctx, now)
	}
	if !c.hooks.enabled() {
		// Turned off while the create was in flight: end the new session at once.
		c.logf("INFO", st.SessionID, "live logging turned off during create: ending the new session")
		c.beginEnding(now, liveEndReasonUser, false, false)
	}
}

func (c *liveController) createFailed(ctx context.Context, now time.Time, err error) {
	he := asLiveHTTPError(err)
	if he == nil {
		c.unavailable = "Live logging server unreachable — retrying."
		c.startAfter = now.Add(c.bo.Next(0) + liveStartRetry)
		c.logf("WARN", "", "create failed (network): %v", err)
		return
	}
	c.logf("WARN", "", "create refused: %d %s %s", he.Status, he.Code, he.Message)
	c.setOtherSession("")
	switch {
	case he.Code == "USER_HAS_SESSION":
		// Checked first: it is also a 409, but with no session of this device to end. Never ended
		// automatically: the player chooses ("End the other session and start here").
		c.unavailable = liveMsgUserHasSession
		c.startAfter = now.Add(liveStartRetry * 5)
		c.setOtherSession(he.SessionID)
	case he.Code == "RATE_LIMITED" || he.Status == http.StatusTooManyRequests:
		c.unavailable = liveMsgRateLimited
		c.startAfter = now.Add(max(he.RetryAfter, liveStartRetry*10))
	case he.Code == "AT_CAPACITY":
		c.unavailable = liveMsgAtCapacity
		c.startAfter = now.Add(max(he.RetryAfter, liveStartRetry))
	case he.Status == http.StatusConflict && he.SessionID != "":
		// This account's open session on this device, for another realm: end it, then start again.
		if _, endErr := c.api.End(ctx, he.SessionID, liveEndReasonUser, true); endErr != nil {
			c.logf("WARN", he.SessionID, "ending the other realm's session failed: %v", endErr)
			c.startAfter = now.Add(liveStartRetry)
		} else {
			c.logf("INFO", he.SessionID, "ended this device's session for another realm")
			c.startAfter = now.Add(2 * time.Second)
		}
	case he.Status == http.StatusConflict:
		c.unavailable = "Another account has a live session open on this PC."
		c.startAfter = now.Add(liveConfigRecheck)
	case he.Status == http.StatusForbidden || he.Status == http.StatusGone || he.Status == http.StatusNotFound:
		c.unavailable = "Live logging is not available for this account."
		c.eligible, c.eligibleUntil = false, now.Add(liveConfigRecheck)
	case he.Status == http.StatusUnauthorized:
		c.unavailable = "Sign in again to use live logging."
		c.startAfter = now.Add(liveConfigRecheck)
	case he.Status == http.StatusBadRequest:
		c.unavailable = "Live logging refused this realm or request."
		c.startAfter = now.Add(liveConfigRecheck)
	default: // other 5xx, 503 RECOVERING / LIVE_SERVICE_UNAVAILABLE, 507 DISK_LOW
		c.unavailable = "Live logging is busy — retrying."
		c.startAfter = now.Add(max(he.RetryAfter, liveStartRetry))
	}
}

func (c *liveController) beginStreaming(now time.Time) {
	c.phase = livePhaseStreaming
	c.cursor = c.st.SourcePoint()
	c.watchPath = c.st.LogPath
	c.watch(c.st.LogPath)
	c.resetForSession(now)
	c.bo.Reset()
	c.retryAt, c.lastSendAt, c.lastHBTry, c.diskLowSince = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	c.lastContact, c.sessionStart = now, now
	c.serverStatus = c.st.Status
	c.batchLimit, c.lastFull, c.noLineAt = liveDefaultBatchRawBytes, false, -1
	c.badBodyRetry, c.renewed401 = false, false
	c.endPending = nil
	c.unavailable, c.fallbackNote = "", ""
	c.setOtherSession("")
}

func (c *liveController) saveState() {
	if err := saveLiveStateFile(c.hooks.statePath, c.st); err != nil {
		c.logf("ERROR", c.st.SessionID, "saving live state failed: %v", err)
	}
}

// --- resume (spec §5.1a) ---

func (c *liveController) stepResume(ctx context.Context, now time.Time) {
	if c.takeEndRequest() != nil {
		c.beginEnding(now, liveEndReasonUser, true, false)
		return
	}
	if !c.hooks.enabled() {
		// Turned off (or off at startup with a saved session): end it instead of resuming.
		c.logf("INFO", c.st.SessionID, "live logging is off: ending the saved session instead of resuming it")
		c.beginEnding(now, liveEndReasonUser, false, false)
		return
	}
	if now.Before(c.retryAt) {
		return
	}
	ans, err := c.api.Status(ctx, c.st.SessionID)
	if err != nil {
		he := asLiveHTTPError(err)
		if he == nil || he.Status == http.StatusUnauthorized || he.Status == http.StatusTooManyRequests || he.Status >= 500 {
			c.markUnreachable(now)
		}
		switch {
		case he != nil && he.Status == http.StatusNotFound:
			// Not this account's, or unknown: nothing to resume or hand off; the tail is untouched.
			c.logf("WARN", c.st.SessionID, "resume: the gateway does not know this session: dropping it (normal upload sends the bytes)")
			c.dropSession()
		case he != nil && he.Status == http.StatusUnauthorized:
			c.unavailable = "Sign in again to continue live logging."
			c.retryAt = now.Add(liveConfigRecheck / 6)
		default:
			wait := c.bo.Next(0)
			if he != nil {
				wait = c.bo.Next(he.RetryAfter)
			}
			c.retryAt = now.Add(wait)
			c.logf("WARN", c.st.SessionID, "resume status check failed (%v): retry in %s", err, wait.Round(time.Second))
		}
		return
	}
	c.bo.Reset()
	c.markReachable()
	c.applyResume(ctx, now, ans, "resume")
}

// applyResume runs decideLiveResume on a status answer.
func (c *liveController) applyResume(ctx context.Context, now time.Time, ans liveStatusAnswer, why string) {
	s := ans.Session
	status := s.Status
	if ans.Gone {
		status = "ABANDONED"
	}
	src, closeSrc := openLiveSource(c.st.LogPath)
	defer closeSrc()
	dec, err := decideLiveResume(c.st, status, s.AckedOffset, src)
	if err != nil {
		c.retryAt = now.Add(c.bo.Next(0))
		c.logf("WARN", c.st.SessionID, "%s: resume check failed: %v", why, err)
		return
	}
	c.logf("INFO", c.st.SessionID, "%s: %s (%s); server %s ack %d", why, dec.Action, dec.Reason, status, s.AckedOffset)
	switch dec.Action {
	case LiveResumeContinue, LiveResumeReanchor:
		c.st.StartOffset = dec.StartOffset
		if err := c.st.recordLiveAck(src, dec.SessionOffset); err != nil {
			c.logf("WARN", c.st.SessionID, "%s: cannot continue at %d: %v; ending (FILE_REPLACED)", why, dec.SourceOffset, err)
			c.beginEnding(now, liveEndReasonReplaced, true, true)
			return
		}
		c.st.Status = status
		c.saveState()
		if c.phase != livePhaseStreaming {
			c.beginStreaming(now)
		} else {
			c.cursor = c.st.SourcePoint()
			c.serverStatus = status
			c.lastSendAt, c.noLineAt = time.Time{}, -1
		}
	case LiveResumeNewSession:
		// The file was replaced or edited: end this one (the server finalizes what it has) and
		// start again from the new file's baseline (spec §5.1a step 3).
		c.st.AckedOffset = s.AckedOffset
		c.beginEnding(now, liveEndReasonReplaced, true, true)
	default: // fallback / ended: the server no longer takes chunks
		h := c.newHandoff(now, s.EndReason)
		h.EndOffset = dec.SourceOffset
		if h.EndOffset >= 0 {
			h.AnchorHash = anchorOrEmpty(src, h.EndOffset)
		}
		h.Status = status
		if ans.Gone {
			h.Outcome = "fallback"
			h.LastError = "SESSION_GONE"
		}
		c.finishSession(now, h)
	}
}

// openLiveSource opens path for the resume check; a missing file reads as empty (replaced).
func openLiveSource(path string) (liveSourceFile, func()) {
	f, err := os.Open(path)
	if err != nil {
		return bytes.NewReader(nil), func() {}
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return bytes.NewReader(nil), func() {}
	}
	return io.NewSectionReader(f, 0, info.Size()), func() { _ = f.Close() }
}

func anchorOrEmpty(src io.ReaderAt, end int64) string {
	h, err := liveAnchorHash(src, end)
	if err != nil {
		return ""
	}
	return h
}

// liveAnchorAt reports whether the 4 KiB before end hash to want.
func liveAnchorAt(src io.ReaderAt, end int64, want string) (bool, error) {
	if want == "" {
		return false, nil
	}
	h, err := liveAnchorHash(src, end)
	if err != nil {
		return false, err
	}
	return h == want, nil
}

// --- streaming ---

func (c *liveController) stepStreaming(ctx context.Context, now time.Time) {
	if r := c.takeEndRequest(); r != nil && c.endPending == nil {
		// Send what is on disk first (a few seconds at most), then end.
		c.endPending, c.endDeadline = r, now.Add(liveUserEndCatchUp)
		c.logf("INFO", c.st.SessionID, "end requested (force=%v): sending the rest first", r.force)
	}
	if c.endPending == nil && !c.hooks.enabled() {
		// The toggle was turned off: like End, send what is on disk first, then end (USER_END).
		c.endPending, c.endDeadline = &liveEndRequest{reason: liveEndReasonUser}, now.Add(liveUserEndCatchUp)
		c.logf("INFO", c.st.SessionID, "live logging turned off: sending the rest, then ending")
	}
	obs := c.observation()
	if !obs.sampled {
		return // the sampler has not read the file yet (just started or resumed)
	}
	if c.endPending != nil && (c.caughtUp(obs) || !now.Before(c.endDeadline)) {
		r := c.endPending
		c.endPending = nil
		c.beginEnding(now, r.reason, r.force, false)
		return
	}
	if now.Before(c.retryAt) {
		return
	}
	if c.st.TokenExpired(now, liveTokenRenewMargin) {
		if !c.renewToken(ctx, now, false) {
			return
		}
	}
	if c.maybeSend(ctx, now, obs) {
		return // one request per step; the state may have changed
	}
	if c.phase != livePhaseStreaming || now.Before(c.retryAt) {
		return
	}
	if now.Sub(c.lastContact) >= liveHeartbeatEvery && now.Sub(c.lastHBTry) >= liveHeartbeatEvery {
		c.heartbeat(ctx, now)
		if c.phase != livePhaseStreaming {
			return
		}
	}
	obs = c.observation()
	// Endings decided by the uploader (spec §5.1a, LL-D16).
	if !obs.flushAt.IsZero() && (c.cursor >= obs.flushSize || c.noLineAt == obs.size) {
		c.logf("INFO", c.st.SessionID, "client flush seen (tail complete at %d): ending (CLIENT_FLUSH)", obs.flushSize)
		c.beginEnding(now, liveEndReasonFlush, false, false)
		return
	}
	exited := (!obs.wowExitAt.IsZero() && now.Sub(obs.wowExitAt) >= liveWowExitGrace) ||
		(!obs.wowRunning && !obs.wowSeenRunning && !obs.lastWowCheck.IsZero() && now.Sub(c.sessionStart) >= liveWowExitGrace)
	if exited && c.caughtUp(obs) {
		c.logf("INFO", c.st.SessionID, "Wow.exe closed and everything is sent: ending (WOW_EXIT)")
		c.beginEnding(now, liveEndReasonWowExit, false, false)
	}
}

// caughtUp: every complete line on disk is acknowledged.
func (c *liveController) caughtUp(obs liveObservation) bool {
	return c.cursor >= obs.size || (c.noLineAt >= 0 && c.noLineAt == obs.size)
}

// maybeSend reads and posts one chunk when one is due. Returns true when a request was made.
func (c *liveController) maybeSend(ctx context.Context, now time.Time, obs liveObservation) bool {
	if !obs.exists || obs.size < c.cursor {
		c.logf("WARN", c.st.SessionID, "log is shorter (%d) than the send point %d: resume check", obs.size, c.cursor)
		c.phase = livePhaseResume
		return true
	}
	if obs.size == c.cursor || c.noLineAt == obs.size {
		return false
	}
	flushing := !obs.flushAt.IsZero() && c.cursor < obs.flushSize
	due := c.lastSendAt.IsZero() || now.Sub(c.lastSendAt) >= liveMinSendInterval || c.lastFull || c.endPending != nil || flushing
	if !due {
		return false
	}
	limit := c.batchLimit
	if flushing {
		limit = min(limit, obs.flushSize-c.cursor) // the session ends at the flush
	}
	f, err := os.Open(c.st.LogPath)
	if err != nil {
		if os.IsNotExist(err) {
			c.phase = livePhaseResume
			return true
		}
		return false // locked for a moment (spec §5.1a #16): next poll
	}
	defer f.Close()
	raw, err := readChunkAt(f, c.cursor, limit)
	switch {
	case errors.Is(err, errLiveSourceTruncated):
		c.logf("WARN", c.st.SessionID, "log truncated under the session: resume check")
		c.phase = livePhaseResume
		return true
	case errors.Is(err, errLiveLineTooLong):
		c.fallback(now, "a log line longer than the chunk limit", true)
		return true
	case err != nil:
		c.logf("WARN", c.st.SessionID, "read at %d failed: %v", c.cursor, err)
		return false
	case raw == nil:
		c.noLineAt = obs.size
		return false
	}
	c.noLineAt = -1
	ch, err := buildChunk(raw, c.cursor-c.st.StartOffset, c.st.Seq+1)
	if err != nil {
		c.fallback(now, "chunk could not be built: "+err.Error(), true)
		return true
	}
	ack, err := c.api.PostChunk(ctx, c.st.SessionID, c.st.IngestToken, ch)
	if err != nil {
		// Failures are paced by the backoff (retryAt), not by the 5 s spacing of sends.
		c.ingestFailed(ctx, now, f, ch, err)
		return true
	}
	c.lastSendAt = now
	c.lastFull = ch.RawLength()+liveMinBatchRawBytes >= limit && limit == c.batchLimit
	c.onAck(now, f, ch, ack)
	return true
}

func (c *liveController) onAck(now time.Time, f *os.File, ch LiveChunk, ack liveAck) {
	c.bo.Reset()
	c.markReachable()
	c.notFoundCount = 0
	c.badBodyRetry, c.renewed401 = false, false
	c.diskLowSince = time.Time{}
	c.batchLimit = liveDefaultBatchRawBytes
	c.st.Seq = ch.Seq
	if err := c.st.recordLiveAck(f, ack.AckedOffset); err != nil {
		c.logf("WARN", c.st.SessionID, "ack %d is not a line end in this file (%v): resume check", ack.AckedOffset, err)
		c.phase = livePhaseResume
		return
	}
	if ack.Status != "" {
		c.st.Status, c.serverStatus = ack.Status, ack.Status
	}
	c.st.UpdatedAt = now.UTC().Format(time.RFC3339)
	c.saveState()
	c.cursor = c.st.SourcePoint()
	c.lastContact, c.lastAckAt = now, now
	c.logf("DEBUG", c.st.SessionID, "chunk seq %d offset %d raw %d gzip %d → ack %d (%s)", ch.Seq, ch.SessionOffset, ch.RawLength(), len(ch.Gzip), ack.AckedOffset, ack.Status)
}

// ingestFailed applies the plan's error table (WP-U2), branching on the code.
func (c *liveController) ingestFailed(ctx context.Context, now time.Time, f *os.File, ch LiveChunk, err error) {
	he := asLiveHTTPError(err)
	if he == nil {
		c.markUnreachable(now)
		wait := c.bo.Next(0)
		c.retryAt = now.Add(wait)
		c.logf("WARN", c.st.SessionID, "chunk at %d: network error (%v): retry in %s", ch.SessionOffset, err, wait.Round(time.Millisecond))
		return
	}
	if he.Status != http.StatusNotFound {
		c.notFoundCount = 0
	}
	c.logf("WARN", c.st.SessionID, "chunk at %d (%d bytes): %d %s", ch.SessionOffset, ch.RawLength(), he.Status, he.Code)
	switch {
	case he.Status == http.StatusConflict:
		if he.Expected == nil {
			c.phase = livePhaseResume
			return
		}
		c.applyResume(ctx, now, liveStatusAnswer{Session: &liveSessionView{Status: "ACTIVE", AckedOffset: *he.Expected}}, "409 "+he.Code)
	case he.Status == http.StatusUnauthorized:
		if c.renewed401 {
			c.fallback(now, "the live token was refused again after renewal", true)
			return
		}
		c.renewToken(ctx, now, true)
	case he.Status == http.StatusBadRequest && he.Code == "BAD_BODY" && !c.badBodyRetry:
		c.badBodyRetry = true // damaged in transit: resend once
		c.lastSendAt = time.Time{}
	case he.Status == http.StatusBadRequest:
		c.fallback(now, "the server refused a chunk ("+he.Code+")", true)
	case he.Status == http.StatusGone && he.Code == "LIVE_DISABLED":
		c.serverEnded(ctx, now, true, "LIVE_DISABLED")
	case he.Status == http.StatusGone:
		c.serverEnded(ctx, now, false, "SESSION_ENDED")
	case he.Status == http.StatusNotFound:
		c.ingestNotFound(ctx, now, he)
	case he.Status == http.StatusRequestEntityTooLarge && he.Code == "BODY_TOO_LARGE":
		c.batchLimit = max(liveMinBatchRawBytes, ch.RawLength()/2)
		c.lastSendAt = time.Time{}
	case he.Status == http.StatusRequestEntityTooLarge:
		c.serverEnded(ctx, now, false, "SESSION_TOO_LARGE")
	case he.Status == http.StatusInsufficientStorage:
		if c.diskLowSince.IsZero() {
			c.diskLowSince = now
		}
		if now.Sub(c.diskLowSince) >= liveDiskLowGiveUp {
			c.fallback(now, "the live server is out of storage", true)
			return
		}
		c.retryAt = now.Add(c.bo.Next(he.RetryAfter))
	case he.Status == http.StatusTooManyRequests || he.Status >= 500:
		c.markUnreachable(now)
		c.retryAt = now.Add(c.bo.Next(he.RetryAfter))
	default:
		c.fallback(now, fmt.Sprintf("unexpected answer %d %s", he.Status, he.Code), true)
	}
}

// renewToken gets a fresh ingest token (POST …/token). Returns true when streaming can go on.
func (c *liveController) renewToken(ctx context.Context, now time.Time, after401 bool) bool {
	ans, err := c.api.RenewToken(ctx, c.st.SessionID)
	if err == nil {
		c.markReachable()
		c.log.redact(ans.IngestToken)
		c.st.IngestToken, c.st.TokenExp = ans.IngestToken, parseLiveExpiry(ans.ExpiresAt, now)
		c.renewed401 = after401
		c.saveState()
		c.lastSendAt = time.Time{}
		c.logf("INFO", c.st.SessionID, "ingest token renewed")
		return true
	}
	he := asLiveHTTPError(err)
	c.logf("WARN", c.st.SessionID, "token renewal failed: %v", err)
	switch {
	case he == nil || he.Status == http.StatusTooManyRequests || he.Status >= 500:
		c.markUnreachable(now)
		ra := time.Duration(0)
		if he != nil {
			ra = he.RetryAfter
		}
		c.retryAt = now.Add(c.bo.Next(ra))
	case he.Status == http.StatusGone && he.Code == "LIVE_DISABLED":
		c.serverEnded(ctx, now, true, "LIVE_DISABLED")
	case he.Status == http.StatusGone:
		c.serverEnded(ctx, now, false, "SESSION_ENDED")
	default:
		// 401 login revoked, 403, 404 not yours: stop live without ending (the gateway refuses
		// this login anyway); the server ends the session on its own (LL-D17).
		h := c.newHandoff(now, "")
		h.EndPending = true
		c.fallbackNote = "Live logging stopped: the uploader login was refused."
		c.finishSession(now, h)
		c.waitWowRestart = true
	}
	return false
}

func (c *liveController) heartbeat(ctx context.Context, now time.Time) {
	c.lastHBTry = now
	ack, err := c.api.Heartbeat(ctx, c.st.SessionID, c.st.IngestToken)
	if err == nil {
		c.lastContact = now
		c.markReachable()
		c.notFoundCount = 0
		if ack.Status != "" && ack.Status != c.serverStatus {
			c.serverStatus, c.st.Status = ack.Status, ack.Status
			c.saveState()
		}
		c.logf("DEBUG", c.st.SessionID, "heartbeat: %s ack %d", ack.Status, ack.AckedOffset)
		return
	}
	he := asLiveHTTPError(err)
	c.logf("WARN", c.st.SessionID, "heartbeat failed: %v", err)
	switch {
	case he == nil:
		// Retried at the next interval; a heartbeat never ends a session (LL-D17).
		c.markUnreachable(now)
	case he.Status == http.StatusUnauthorized:
		c.renewToken(ctx, now, false)
	case he.Status == http.StatusGone && he.Code == "LIVE_DISABLED":
		c.serverEnded(ctx, now, true, "LIVE_DISABLED")
	case he.Status == http.StatusGone:
		c.serverEnded(ctx, now, false, "SESSION_ENDED")
	case he.Status == http.StatusNotFound:
		c.ingestNotFound(ctx, now, he)
	}
}

// ingestNotFound: an ingest / heartbeat 404. Only code SESSION_NOT_FOUND is live_service's own
// answer (it does not know the session); a 404 without it (an HTML page from nginx / a proxy) is
// a routing fault, retried with backoff. Either way, liveNotFoundMax in a row → fall back.
func (c *liveController) ingestNotFound(ctx context.Context, now time.Time, he *liveHTTPError) {
	c.notFoundCount++
	if c.notFoundCount >= liveNotFoundMax {
		c.fallback(now, fmt.Sprintf("the live server answered 404 %d times in a row", c.notFoundCount), true)
		return
	}
	if he.Code != "SESSION_NOT_FOUND" {
		c.retryAt = now.Add(c.bo.Next(he.RetryAfter))
		return
	}
	c.notFound(ctx, now)
}

// notFound: live_service does not know the session. Ended or gone → hand it off and fall back for
// the rest; still open on the gateway → resume after a backoff (live_service may be recovering it).
func (c *liveController) notFound(ctx context.Context, now time.Time) {
	ans, err := c.api.Status(ctx, c.st.SessionID)
	if err != nil {
		if he := asLiveHTTPError(err); he != nil && he.Status == http.StatusNotFound {
			c.fallback(now, "the session is unknown to the server", false)
			return
		}
		c.retryAt = now.Add(c.bo.Next(0))
		return
	}
	c.applyResume(ctx, now, ans, "404")
	if !ans.Gone && liveStatusAcceptsChunks(ans.Session.Status) {
		if c.phase == livePhaseStreaming {
			c.retryAt = now.Add(c.bo.Next(0)) // still open: resend after a backoff, not at once
		}
		return
	}
	c.waitWowRestart = true
	c.fallbackNote = "Live logging stopped: the server lost this session. " + liveFallbackDetailBase
}

// serverEnded: the server no longer takes chunks (410, 413 SESSION_TOO_LARGE). The status call
// gives the final ack for the handoff. LIVE_DISABLED → fall back; otherwise a new session takes
// the rest (plan WP-U2 table).
func (c *liveController) serverEnded(ctx context.Context, now time.Time, disabled bool, code string) {
	ack, status, gone := c.st.AckedOffset, "ENDING", false
	if ans, err := c.api.Status(ctx, c.st.SessionID); err == nil {
		ack, status, gone = ans.Session.AckedOffset, ans.Session.Status, ans.Gone
	}
	c.logf("INFO", c.st.SessionID, "server ended the session (%s, %s, ack %d)", code, status, ack)
	h := c.newHandoff(now, code)
	h.Status = status
	h.EndOffset, h.AnchorHash = c.endOffsetFor(ack)
	if gone {
		h.Outcome, h.LastError = "fallback", "SESSION_GONE"
	}
	c.finishSession(now, h)
	if disabled {
		c.eligible, c.eligibleUntil = false, now.Add(liveConfigRecheck)
		c.waitWowRestart = true
		c.fallbackNote = "Live logging was turned off for this account. " + liveFallbackDetailBase
	}
}

// fallback stops streaming this session. endOnServer: the session is still open there and is
// ended (USER_END), so the server finalizes what it has. No new session until Wow.exe restarts.
func (c *liveController) fallback(now time.Time, why string, endOnServer bool) {
	c.logf("WARN", c.st.SessionID, "falling back to the normal upload path: %s", why)
	c.fallbackNote = "Live logging stopped (" + why + "). " + liveFallbackDetailBase
	if endOnServer {
		c.beginEnding(now, liveEndReasonUser, true, false)
		c.afterEnd = func() { c.waitWowRestart = true }
		return
	}
	h := c.newHandoff(now, "")
	h.EndPending = true
	c.finishSession(now, h)
	c.waitWowRestart = true
}

// endOffsetFor maps a session ack to the source offset where its bytes end, with the anchor for
// the later tail move; (-1, "") when this file no longer holds the session's bytes there.
func (c *liveController) endOffsetFor(ack int64) (int64, string) {
	end := c.st.StartOffset + ack
	if end < 0 {
		return -1, ""
	}
	src, closeSrc := openLiveSource(c.st.LogPath)
	defer closeSrc()
	if ok, _ := liveAnchorMatches(c.st, src, c.st.SourcePoint()); !ok || end > src.Size() {
		return -1, ""
	}
	h, err := liveAnchorHash(src, end)
	if err != nil {
		return -1, ""
	}
	return end, h
}

// --- ending ---

// beginEnding moves to the end call. unknownEnd: the file no longer holds the session's bytes
// (never move the tail for it).
func (c *liveController) beginEnding(now time.Time, reason string, force, unknownEnd bool) {
	c.phase = livePhaseEnding
	c.endReason, c.endForce, c.endUnknown = reason, force, unknownEnd
	c.retryAt = time.Time{}
	c.bo.Reset()
	c.logf("INFO", c.st.SessionID, "ending (%s, force=%v)", reason, force)
}

func (c *liveController) stepEnding(ctx context.Context, now time.Time) {
	c.takeEndRequest() // already ending
	if now.Before(c.retryAt) {
		return
	}
	view, err := c.api.End(ctx, c.st.SessionID, c.endReason, c.endForce)
	ack, pending := c.st.AckedOffset, false
	if err != nil {
		he := asLiveHTTPError(err)
		if he == nil || he.Status == http.StatusTooManyRequests || he.Status >= 500 {
			c.markUnreachable(now)
			ra := time.Duration(0)
			if he != nil {
				ra = he.RetryAfter
			}
			wait := c.bo.Next(ra)
			c.retryAt = now.Add(wait)
			c.logf("WARN", c.st.SessionID, "end failed (%v): retry in %s", err, wait.Round(time.Second))
			return
		}
		// 401/403/404/400: the end cannot go through this login; the handoff re-sends it while the
		// server still reports the session open, and the server's own timers end it otherwise.
		c.logf("WARN", c.st.SessionID, "end refused (%v): handing off without it", err)
		pending = true
	} else if view.ID != "" || view.Status != "" {
		ack = view.AckedOffset
	}
	h := c.newHandoff(now, c.endReason)
	h.EndPending = pending
	if view.Status != "" {
		h.Status = view.Status
	}
	if c.endUnknown {
		h.EndOffset, h.AnchorHash = -1, ""
	} else {
		h.EndOffset, h.AnchorHash = c.endOffsetFor(ack)
	}
	c.logf("INFO", c.st.SessionID, "ended (%s): server ack %d, source end %d", c.endReason, ack, h.EndOffset)
	reason := c.endReason
	after := c.afterEnd
	c.afterEnd = nil
	c.finishSession(now, h)
	if reason == liveEndReasonUser && after == nil {
		c.waitWowRestart = true // the user ended it: no new session from the logout write
	}
	if after != nil {
		after()
	}
}

// newHandoff describes the current session as ended.
func (c *liveController) newHandoff(now time.Time, reason string) *liveHandoff {
	return &liveHandoff{
		SessionID: c.st.SessionID, LogPath: c.st.LogPath, Server: c.st.Server, ViewerURL: c.viewerURL,
		StartOffset: max(c.st.StartOffset, 0), EndOffset: -1, EndReason: reason,
		EndedAt: now.UTC().Format(time.RFC3339), Status: "ENDING",
	}
}

// finishSession hands the session off and returns to idle; a later session in this file starts
// where this one ended.
func (c *liveController) finishSession(now time.Time, h *liveHandoff) {
	c.handoffs = append(c.handoffs, h)
	c.saveHandoffs()
	if err := removeLiveStateFile(c.hooks.statePath); err != nil {
		c.logf("WARN", h.SessionID, "removing live state failed: %v", err)
	}
	c.dropSessionMemory()
	obs := c.observation()
	switch {
	case h.LogPath == c.watchPath && h.EndOffset >= 0:
		c.hint, c.hintAnchor, c.baseSize = h.EndOffset, h.AnchorHash, h.EndOffset
	case h.EndReason == liveEndReasonReplaced && obs.exists && obs.size <= liveMaxStartBacklog:
		// A replaced file (spec §5.1a #15): everything in the new file is new; chooseStart still
		// prefers the auto-upload tail when there is one.
		c.hint, c.baseSize = -1, 0
	case obs.exists:
		c.hint, c.baseSize = -1, obs.size
	}
	c.emitStatus(now)
}

// dropSession forgets a session without a handoff (the gateway does not know it).
func (c *liveController) dropSession() {
	_ = removeLiveStateFile(c.hooks.statePath)
	c.dropSessionMemory()
}

func (c *liveController) dropSessionMemory() {
	c.phase = livePhaseIdle
	c.st = LiveState{}
	c.viewerURL = ""
	c.endPending = nil
	c.retryAt = time.Time{}
	c.bo.Reset()
	c.unreachableSince, c.notFoundCount = time.Time{}, 0
}

// --- handoff (LL-D11: after finalize, the tail moves to the session's end) ---

func (c *liveController) loadHandoffs() {
	data, err := os.ReadFile(c.hooks.handoffPath)
	if err != nil {
		return
	}
	var list []*liveHandoff
	if err := json.Unmarshal(data, &list); err != nil {
		c.logf("WARN", "", "live handoff file unreadable, ignoring it: %v", err)
		return
	}
	c.handoffs = list
}

func (c *liveController) saveHandoffs() {
	if len(c.handoffs) == 0 {
		_ = os.Remove(c.hooks.handoffPath)
		return
	}
	data, err := json.MarshalIndent(c.handoffs, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.hooks.handoffPath), 0755); err != nil {
		return
	}
	tmp := c.hooks.handoffPath + ".tmp"
	if err := writeFileSynced(tmp, data, 0600); err != nil {
		c.logf("ERROR", "", "saving live handoffs failed: %v", err)
		return
	}
	if err := os.Rename(tmp, c.hooks.handoffPath); err != nil {
		c.logf("ERROR", "", "saving live handoffs failed: %v", err)
	}
}

func (c *liveController) pollHandoffs(ctx context.Context, now time.Time) {
	changed := false
	c.mu.Lock()
	sel, reopen := c.selected, c.reopen
	c.selected, c.reopen = nil, false
	c.mu.Unlock()
	for _, h := range c.handoffs {
		if sel[h.SessionID] && !h.Picked {
			h.Picked, h.MonitorStarted, changed = true, true, true
		}
		if reopen && h.Outcome == "" && !h.Picked && h.awaitingSelection() {
			h.prompted, h.nextPollAt = false, time.Time{} // shown again at this poll
		}
	}
	for _, h := range c.handoffs {
		if h.Outcome != "" || now.Before(h.nextPollAt) {
			continue
		}
		changed = c.pollHandoff(ctx, now, h) || changed
	}
	// FIFO: the tail moves in session order, so a later session never skips an earlier one's bytes.
	for len(c.handoffs) > 0 && c.handoffs[0].Outcome != "" {
		h := c.handoffs[0]
		c.handoffs = c.handoffs[1:]
		c.resolveHandoff(h)
		changed = true
	}
	if changed {
		c.saveHandoffs()
		c.emitStatus(now)
	}
}

func (h *liveHandoff) awaitingSelection() bool {
	return h.FinalizeOutcome == "AWAITING_SELECTION" || h.Status == "AWAITING_SELECTION"
}

// handoffUnreachable notes a failed status poll; true when the handoff waited too long for the
// server (liveUnreachableGiveUp) and falls back.
func (c *liveController) handoffUnreachable(now time.Time, h *liveHandoff) bool {
	if h.UnreachableSince == "" {
		h.UnreachableSince = now.UTC().Format(time.RFC3339)
		return false
	}
	since, err := time.Parse(time.RFC3339, h.UnreachableSince)
	if err != nil || now.Sub(since) < liveUnreachableGiveUp {
		return false
	}
	h.Outcome, h.LastError = "fallback", "UNREACHABLE"
	c.logf("WARN", h.SessionID, "handoff: server unreachable or login refused since %s: giving up (normal upload sends the bytes)", h.UnreachableSince)
	return true
}

// pollHandoff reads one ended session's status. Returns true when it changed.
func (c *liveController) pollHandoff(ctx context.Context, now time.Time, h *liveHandoff) bool {
	h.nextPollAt = now.Add(liveHandoffPollFast)
	if ended, err := time.Parse(time.RFC3339, h.EndedAt); err == nil && now.Sub(ended) > liveHandoffMaxAge {
		h.Outcome, h.LastError = "fallback", "UPLOADER_GAVE_UP"
		return true
	}
	ans, err := c.api.Status(ctx, h.SessionID)
	if err != nil {
		he := asLiveHTTPError(err)
		switch {
		case he != nil && (he.Status == http.StatusNotFound || he.Status == http.StatusForbidden):
			h.Outcome, h.LastError = "fallback", "SESSION_NOT_FOUND"
			return true
		case he != nil && he.Status == http.StatusUnauthorized:
			h.nextPollAt = now.Add(liveConfigRecheck / 6)
		default:
			h.nextPollAt = now.Add(liveHandoffPollSlow)
		}
		return c.handoffUnreachable(now, h)
	}
	s := ans.Session
	prev := fmt.Sprintf("%s/%d/%v/%s/%v/%v/%s/%s", h.Status, h.PreprocessID, h.FinalLogIDs, h.LastError, h.MonitorStarted, h.EndPending, h.FinalizeOutcome, h.UnreachableSince)
	h.Status, h.PreprocessID, h.FinalLogIDs, h.LastError = s.Status, s.PreprocessID, s.FinalLogIDs, s.LastError
	h.UnreachableSince = ""
	if s.FinalizeOutcome.Present {
		h.FinalizeOutcome = s.FinalizeOutcome.Value
	}
	switch {
	case ans.Gone:
		h.Outcome, h.LastError = "fallback", "SESSION_GONE"
	case s.Status == "FINALIZED":
		h.Outcome = "final"
	case s.Status == "FAILED":
		h.Outcome = "fallback"
	case s.Status == "ABANDONED" && ans.Source == "db":
		// live_service forgot it: a report exists only when final logs were recorded.
		if len(s.FinalLogIDs) > 0 {
			h.Outcome = "final"
		} else {
			h.Outcome = "fallback"
		}
	case h.awaitingSelection():
		// The player picks the raids. A job monitor already running (an earlier QUEUED read) never
		// hides the picker; only a pick already queued does.
		h.nextPollAt = now.Add(liveHandoffPollSlow)
		if !h.prompted && !h.Picked && s.PreprocessID > 0 {
			c.promptSelection(ctx, h)
		}
	case h.FinalizeOutcome == "QUEUED" && s.PreprocessID > 0:
		c.startHandoffMonitor(ctx, h, "finalize queued")
	case !s.FinalizeOutcome.Present && s.Status == "FINALIZING" && s.PreprocessID > 0:
		// Old gateway without finalizeOutcome: infer QUEUED from FINALIZING + preprocessId seen at
		// least liveQueuedInferGap apart (an AWAITING_SELECTION would have shown by then).
		if h.queuedFirstAt.IsZero() {
			h.queuedFirstAt = now
		} else if now.Sub(h.queuedFirstAt) >= liveQueuedInferGap {
			c.startHandoffMonitor(ctx, h, "finalize looks queued (old gateway)")
		}
	case liveStatusAcceptsChunks(s.Status) && h.EndPending:
		if _, err := c.api.End(ctx, h.SessionID, liveEndReasonUser, true); err == nil {
			h.EndPending = false
		}
	}
	now2 := fmt.Sprintf("%s/%d/%v/%s/%v/%v/%s/%s", h.Status, h.PreprocessID, h.FinalLogIDs, h.LastError, h.MonitorStarted, h.EndPending, h.FinalizeOutcome, h.UnreachableSince)
	if now2 != prev || h.Outcome != "" {
		c.logf("INFO", h.SessionID, "handoff: %s outcome %q preprocess %d final logs %v error %q result %q", h.Status, h.FinalizeOutcome, h.PreprocessID, h.FinalLogIDs, h.LastError, h.Outcome)
		return true
	}
	return false
}

// startHandoffMonitor watches a QUEUED finalize's jobs with the existing job monitor (once).
func (c *liveController) startHandoffMonitor(ctx context.Context, h *liveHandoff, why string) {
	if h.MonitorStarted {
		return
	}
	h.MonitorStarted = true
	instances, _, _ := c.api.Instances(ctx, h.PreprocessID)
	c.logf("INFO", h.SessionID, "%s (preprocess %d): watching its jobs", why, h.PreprocessID)
	if c.hooks.monitorJob != nil {
		c.hooks.monitorJob(h.PreprocessID, h.Server, instances)
	}
}

// promptSelection asks the player to pick the raids of a session that finalized into several
// (event live_instances_ready, its own event so a cancel never reaches the auto-upload picker's
// AbandonAutoUploadInstanceSelection). The pick comes back through EnqueueLiveSelection (or
// EnqueueAutoUploadJobs with the live marker as stagingPath); CancelLiveSelection leaves it open.
// Shown again at each app start and on ReopenLiveSelection until picked.
func (c *liveController) promptSelection(ctx context.Context, h *liveHandoff) {
	instances, multi, err := c.api.Instances(ctx, h.PreprocessID)
	if err != nil || len(instances) == 0 {
		c.logf("WARN", h.SessionID, "reading the raids of preprocess %d failed: %v", h.PreprocessID, err)
		return
	}
	h.prompted = true
	c.logf("INFO", h.SessionID, "several raids (%d): asking the player to pick", len(instances))
	if c.hooks.showWindow != nil {
		c.hooks.showWindow()
	}
	c.emit("live_instances_ready", map[string]interface{}{
		"sessionId":                  h.SessionID,
		"preprocessId":               h.PreprocessID,
		"instances":                  instances,
		"hasMultipleDetectedServers": multi,
		"defaultServer":              h.Server,
		"stagingPath":                liveSelectionMarker + h.SessionID,
		"sourceLogPath":              h.LogPath,
		"viewerUrl":                  h.ViewerURL,
	})
}

// selectionQueued notes that the player's pick for a session was queued (its jobs are monitored).
func (c *liveController) selectionQueued(sessionID string) {
	// Called from a bound method (UI goroutine): the loop applies it (pollHandoffs).
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.selected == nil {
		c.selected = map[string]bool{}
	}
	c.selected[sessionID] = true
}

// requestReopenSelection shows the raid picker again for sessions still awaiting a pick.
func (c *liveController) requestReopenSelection() {
	c.mu.Lock()
	c.reopen = true
	c.mu.Unlock()
}

// --- Twitch notice and the other PC's session (2026-12-09) ---

func (c *liveController) setStream(in *LiveStreamInfo, now time.Time) {
	n := liveStreamNotice(in)
	c.mu.Lock()
	c.stream, c.streamAt = n, now
	c.mu.Unlock()
}

func (c *liveController) streamFetchedAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.streamAt
}

// refreshStream reads GET /config again for the Twitch notice (the Live screen opened, a session
// started). Safe from the UI goroutine: it touches only mu-guarded fields; the loop's next
// publish sends the change. A failed read keeps the last answer.
func (c *liveController) refreshStream(ctx context.Context, now time.Time) (*LiveStreamInfo, error) {
	cfg, err := c.api.Config(ctx)
	if err != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.stream, err
	}
	c.setStream(cfg.Stream, now)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stream, nil
}

func sameLiveStream(a, b *LiveStreamInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (c *liveController) setOtherSession(id string) {
	c.mu.Lock()
	c.otherSession = strings.TrimSpace(id)
	c.mu.Unlock()
}

func (c *liveController) takeRetryCreate() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.retryCreate
	c.retryCreate = false
	return r
}

// endOtherSession is "End the other session and start here" (UI goroutine): ends this account's
// session open on another PC (the one the last USER_HAS_SESSION named; no other id is accepted)
// with the account login, then lets the loop create again at once. The gateway allows the owner
// from any PC; the server finalizes what that session received, as for any end. 404 (the server
// no longer has it open) counts as ended.
func (c *liveController) endOtherSession(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	c.mu.Lock()
	want := c.otherSession
	c.mu.Unlock()
	if id == "" || id != want {
		return fmt.Errorf("%s: it is no longer the session blocking this PC", liveMsgOtherEndFailed)
	}
	_, err := c.api.End(ctx, id, liveEndReasonUser, true)
	if he := asLiveHTTPError(err); he != nil && he.Status == http.StatusNotFound {
		err = nil
	}
	if err != nil {
		c.logf("WARN", id, "ending the other PC's session failed: %v", err)
		if he := asLiveHTTPError(err); he != nil {
			if he.Message != "" {
				return fmt.Errorf("%s: %s", liveMsgOtherEndFailed, he.Message)
			}
			return fmt.Errorf("%s (HTTP %d). Try again.", liveMsgOtherEndFailed, he.Status)
		}
		return fmt.Errorf("%s: the server could not be reached. Try again.", liveMsgOtherEndFailed)
	}
	c.logf("INFO", id, "ended this account's session on another PC (player's choice): starting here")
	c.mu.Lock()
	if c.otherSession == id {
		c.otherSession = ""
	}
	c.retryCreate = true
	c.mu.Unlock()
	return nil
}

// requestStopWaiting is "Stop waiting": auto-upload stops waiting for live (StopLiveWaiting).
func (c *liveController) requestStopWaiting() {
	c.mu.Lock()
	c.stopWait = true
	c.mu.Unlock()
}

// applyStopWaiting (loop): every open handoff becomes a fallback (tail untouched: the normal
// upload path sends those bytes) and a session being ended is handed off the same way (the server
// ends it on its own timers). A streaming session is not touched: End or the toggle stop it.
func (c *liveController) applyStopWaiting(now time.Time) {
	c.mu.Lock()
	req := c.stopWait
	c.stopWait = false
	c.mu.Unlock()
	if !req {
		return
	}
	c.logf("INFO", c.st.SessionID, "stop waiting: open handoffs fall back, auto-upload takes over")
	if c.phase == livePhaseEnding {
		h := c.newHandoff(now, c.endReason)
		h.EndPending = true
		c.afterEnd = nil
		c.finishSession(now, h)
		c.waitWowRestart = true
	}
	for _, h := range c.handoffs {
		if h.Outcome == "" {
			h.Outcome, h.LastError = "fallback", "USER_STOPPED_WAITING"
		}
	}
}

// resolveHandoff applies a finished handoff: a built report moves the auto-upload tail to the
// session's end (only when the tail already reaches the session's start, so no earlier byte is
// skipped, and the file still holds the session's bytes); otherwise the tail stays.
func (c *liveController) resolveHandoff(h *liveHandoff) {
	if h.Outcome == "final" && !h.MonitorStarted && c.hooks.notifyFinal != nil {
		c.hooks.notifyFinal(h.PreprocessID, h.FinalLogIDs)
	}
	c.emit("live_handoff_done", map[string]interface{}{
		"sessionId": h.SessionID, "outcome": h.Outcome, "finalLogIds": h.FinalLogIDs, "lastError": h.LastError,
	})
	if h.Outcome != "final" {
		c.logf("INFO", h.SessionID, "handoff done without a live report (%s): tail left for the normal upload path", h.LastError)
		return
	}
	if h.EndOffset <= 0 {
		return
	}
	tail, err := c.hooks.loadTail()
	if err != nil || tail.BaselineEstablishedAt == "" {
		return
	}
	if !tailEndsAtOffset(h.LogPath, tail.TailFingerprint, tail.LastByteOffset) {
		// The tail's offset is not where its fingerprint ends in this file (another / replaced
		// file): its number cannot be compared with the session's offsets.
		c.logf("WARN", h.SessionID, "tail %d does not end at its fingerprint in this log: not moving it", tail.LastByteOffset)
		return
	}
	if tail.LastByteOffset < h.StartOffset {
		c.logf("WARN", h.SessionID, "tail %d is before the session start %d: not moving it (bytes in between upload normally)", tail.LastByteOffset, h.StartOffset)
		return
	}
	src, closeSrc := openLiveSource(h.LogPath)
	ok, _ := liveAnchorAt(src, h.EndOffset, h.AnchorHash)
	closeSrc()
	if !ok {
		c.logf("WARN", h.SessionID, "the log no longer holds the session's bytes at %d: tail not moved", h.EndOffset)
		return
	}
	if err := c.hooks.advanceTail(h.LogPath, h.EndOffset); err != nil {
		c.logf("WARN", h.SessionID, "moving the tail to %d failed: %v", h.EndOffset, err)
		return
	}
	c.logf("INFO", h.SessionID, "tail moved to the session end %d", h.EndOffset)
}

// --- status for the UI ---

func (c *liveController) buildStatus(now time.Time) LiveStatus {
	obs := c.observation()
	s := LiveStatus{Enabled: c.hooks.enabled(), FallbackAutoUpload: c.fallbackAuto, WowRunning: obs.wowRunning}
	switch c.phase {
	case livePhaseStreaming:
		s.State = "live"
		if c.serverStatus == "PAUSED" || (!obs.lastGrowthAt.IsZero() && now.Sub(obs.lastGrowthAt) >= livePausedAfter) {
			s.State, s.Detail = "paused", "Raid finished? Waiting for the game to write."
		}
		s.FlushSeen = !obs.flushAt.IsZero()
		s.BacklogBytes = max(obs.size-c.cursor, 0)
		s.LastGrowthAt = formatTimeRFC3339(obs.lastGrowthAt)
		s.StartedAt = formatTimeRFC3339(c.sessionStart)
	case livePhaseResume:
		s.State, s.Detail = "resuming", "Reconnecting to the live session."
	case livePhaseEnding:
		s.State, s.Detail = "ending", "Ending the live session."
	default:
		s.State = "idle"
		if !s.Enabled {
			s.State = "off"
		} else if c.fallbackNote != "" {
			s.State, s.Detail = "fallback", c.fallbackNote
		} else if c.unavailable != "" {
			s.State, s.Detail = "unavailable", c.unavailable
		}
	}
	if c.phase != livePhaseIdle {
		s.SessionID, s.ViewerURL, s.Server = c.st.SessionID, c.viewerURL, c.st.Server
		s.ServerStatus, s.BytesSent = c.serverStatus, c.st.AckedOffset
		s.LastAckAt = formatTimeRFC3339(c.lastAckAt)
	}
	awaiting := false
	for _, h := range c.handoffs {
		s.Handoffs = append(s.Handoffs, LiveHandoffStatus{SessionID: h.SessionID, ViewerURL: h.ViewerURL, Status: h.Status,
			EndReason: h.EndReason, PreprocessID: h.PreprocessID, FinalLogIDs: h.FinalLogIDs, LastError: h.LastError,
			FinalizeOutcome: h.FinalizeOutcome, Picked: h.Picked})
		if h.Outcome == "" && !h.Picked && h.awaitingSelection() {
			awaiting = true
		}
	}
	if c.phase == livePhaseIdle && len(s.Handoffs) > 0 && s.State != "fallback" {
		s.State = "finalizing"
		s.Detail = "Building the final report of the live session."
		if awaiting {
			s.State, s.Detail = "awaiting_selection", "Choose which raids of the live session to keep."
		}
	}
	switch {
	case c.phase == livePhaseStreaming || c.phase == livePhaseResume:
		s.GuardReason = "Live logging is sending this raid: auto-upload waits until its report is built."
	case c.phase == livePhaseEnding:
		s.GuardReason = "Ending the live session: auto-upload waits until its report is built."
		s.CanStopWaiting = true
	case awaiting:
		s.GuardReason = "Auto-upload waits until you choose which raids of the live session to keep."
		s.CanStopWaiting = true
	case len(c.handoffs) > 0:
		s.GuardReason = "Auto-upload waits until the live session's report is built."
		s.CanStopWaiting = true
	}
	c.mu.Lock()
	s.Stream = c.stream
	if s.State == "unavailable" && c.unavailable == liveMsgUserHasSession {
		s.OtherSessionID = c.otherSession
	}
	c.mu.Unlock()
	return s
}

func (c *liveController) emitStatus(now time.Time) { c.publish(now, true) }

func (c *liveController) emit(name string, data any) {
	if c.hooks.emit != nil {
		c.hooks.emit(name, data)
	}
}

// publish stores the status for GetLiveStatus and emits "live_status" when the state changed,
// or every 2 s while counters move.
func (c *liveController) publish(now time.Time, force bool) {
	s := c.buildStatus(now)
	c.mu.Lock()
	prev := c.pub
	c.pub = s
	changed := prev.State != s.State || prev.Detail != s.Detail || prev.SessionID != s.SessionID || len(prev.Handoffs) != len(s.Handoffs) ||
		prev.FlushSeen != s.FlushSeen || prev.ServerStatus != s.ServerStatus || prev.GuardReason != s.GuardReason ||
		prev.OtherSessionID != s.OtherSessionID || !sameLiveStream(prev.Stream, s.Stream)
	counters := prev.BytesSent != s.BytesSent || prev.BacklogBytes != s.BacklogBytes
	emit := force || changed || (counters && now.Sub(c.pubAt) >= 2*time.Second)
	if emit {
		c.pubAt = now
	}
	c.mu.Unlock()
	if emit {
		c.emit("live_status", s)
	}
}

func (c *liveController) status() LiveStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pub
}

// liveSourceFingerprint is the create body's sourceFingerprint: the anchor hash at the start.
func liveSourceFingerprint(src io.ReaderAt, start int64) string {
	h, err := liveAnchorHash(src, start)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(h))
	return hex.EncodeToString(sum[:16])
}

// --- app wiring ---

func (a *App) liveHandoffPath() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(configDir, "WoWLogsUploader", liveHandoffFileName)
}

// liveConfig is the part of the config live logging reads from its goroutines, read under configMu.
type liveConfig struct {
	enabled, debug bool
	logDir, server string
}

func (a *App) liveConfig() liveConfig {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return liveConfig{enabled: a.config.LiveLoggingEnabled, debug: a.config.LiveDebugLog,
		logDir: strings.TrimSpace(a.config.LogDirectory), server: strings.TrimSpace(a.config.DefaultServer)}
}

func (a *App) liveHooks() liveHooks {
	return liveHooks{
		enabled:  func() bool { return a.liveConfig().enabled },
		debugLog: func() bool { return a.liveConfig().debug },
		logPath: func() string {
			if dir := a.liveConfig().logDir; dir != "" {
				return combatLogPath(dir)
			}
			return ""
		},
		server:      func() string { return a.liveConfig().server },
		deviceID:    a.ensureDeviceID,
		blockReason: func() string { return a.autoUploadBlockReason(a.liveConfig().server) },
		wowRunning:  isWowProcessRunning,
		siteBase:    func() string { return a.viewLogURL },
		statePath:   a.liveStatePath(),
		handoffPath: a.liveHandoffPath(),
		loadTail:    a.loadTailState,
		advanceTail: a.advanceTailFingerprintToOffset,
		emit: func(name string, data any) {
			if a.ctx != nil {
				liveEventsEmit(a.ctx, name, data)
			}
			if s, ok := data.(LiveStatus); ok && name == "live_status" {
				a.updateTrayLive(liveStatusViewerURL(s) != "")
			}
		},
		showWindow: a.showMainWindow,
		monitorJob: func(preprocessID int, server string, instances []Instance) {
			a.uploadSources.Store(preprocessID, uploadSource{Source: historySourceAuto, ServerName: server})
			a.recordUploadStarted(preprocessID, instances, false)
			a.startJobMonitor(preprocessID, nil, "")
		},
		notifyFinal: func(preprocessID int, logIDs []int) {
			for _, id := range logIDs {
				if a.ctx != nil {
					liveEventsEmit(a.ctx, "job_notification", map[string]interface{}{"logId": id, "status": "uploaded", "viewLogURL": a.viewLogURL})
				}
			}
			a.notifyUploadResult(preprocessID, jobOutcomeAllUploaded)
		},
	}
}

// liveFilesExist: a session or handoff left by an earlier run (the loop must finish it even when
// the user turned live logging off meanwhile).
func liveFilesExist(h liveHooks) bool {
	for _, p := range []string{h.statePath, h.handoffPath} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// startLiveLogging runs the controller when live logging is on, or when an earlier run left a
// session or handoff to finish. With the flag off and no files, nothing starts.
func (a *App) startLiveLogging() {
	a.liveMu.Lock()
	defer a.liveMu.Unlock()
	if a.live != nil && a.live.isRunning() {
		return // its loop sees the flag at the next tick (exitIfIdleAndOff re-reads it)
	}
	hooks := a.liveHooks()
	if !a.liveConfig().enabled && !liveFilesExist(hooks) {
		return
	}
	c := newLiveController(hooks, newLiveAPI(a.apiBaseURL, a.authToken, time.Now), time.Now, newLiveLogger(liveLogDir(), time.Now))
	c.log.redact(a.authToken())
	c.load()
	a.live = c
	c.start()
}

// stopLiveLogging stops the goroutines (app shutdown). An open session is not ended: the next
// start resumes it (spec §5.1a #8).
func (a *App) stopLiveLogging() {
	a.liveMu.Lock()
	c := a.live
	a.liveMu.Unlock()
	if c != nil {
		c.stop(3 * time.Second)
	}
}

// liveBlocksAutoUpload is the auto-upload guard (plan WP-U2): true while a live session is open,
// resuming or ending, or an ended one is still finalizing or awaiting the raid pick. Always false
// when live logging never ran.
func (a *App) liveBlocksAutoUpload() bool {
	a.liveMu.Lock()
	c := a.live
	a.liveMu.Unlock()
	return c != nil && c.blocking.Load()
}

// GetLiveLoggingEnabled reports the live logging toggle.
func (a *App) GetLiveLoggingEnabled() bool { return a.liveConfig().enabled }

// SetLiveLoggingEnabled saves the toggle. Turning it off ends an open session (USER_END, after
// sending what is on disk) and a saved one instead of resuming it; the loop reads the flag each
// tick. Ended sessions' reports are still watched to the end.
func (a *App) SetLiveLoggingEnabled(enabled bool) error {
	a.configMu.Lock()
	a.config.LiveLoggingEnabled = enabled
	a.configMu.Unlock()
	if err := a.saveConfig(); err != nil {
		return err
	}
	if enabled {
		a.startLiveLogging()
	}
	return nil
}

// GetLiveDebugLog / SetLiveDebugLog: per-chunk lines in the live diagnostics log.
func (a *App) GetLiveDebugLog() bool { return a.liveConfig().debug }

func (a *App) SetLiveDebugLog(enabled bool) error {
	a.configMu.Lock()
	a.config.LiveDebugLog = enabled
	a.configMu.Unlock()
	return a.saveConfig()
}

// GetLiveStatus returns the live session state for the UI.
func (a *App) GetLiveStatus() LiveStatus {
	a.liveMu.Lock()
	c := a.live
	a.liveMu.Unlock()
	if c == nil {
		enabled := a.liveConfig().enabled
		state := "off"
		if enabled {
			state = "idle"
		}
		return LiveStatus{Enabled: enabled, State: state}
	}
	return c.status()
}

func (a *App) liveController() *liveController {
	a.liveMu.Lock()
	defer a.liveMu.Unlock()
	return a.live
}

// StopLiveWaiting is "Stop waiting for live": sessions being ended or finalized are no longer
// waited for (their bytes go through auto-upload or a manual upload; the tail is not moved for
// them), so auto-upload resumes. A streaming session is not touched (EndLiveSession ends it).
func (a *App) StopLiveWaiting() error {
	c := a.liveController()
	if c == nil {
		return fmt.Errorf("live logging is not waiting for anything")
	}
	c.requestStopWaiting()
	return nil
}

// ReopenLiveSelection shows the raid picker (live_instances_ready) again for live sessions still
// awaiting a pick. The picker is also shown again at each app start.
func (a *App) ReopenLiveSelection() error {
	c := a.liveController()
	if c == nil {
		return fmt.Errorf("no live session awaits a raid pick")
	}
	c.requestReopenSelection()
	return nil
}

// EnqueueLiveSelection queues the raids picked in a live picker (live_instances_ready).
func (a *App) EnqueueLiveSelection(sessionID string, preprocessID int, selected []Instance) (string, error) {
	return a.enqueueLiveSelection(preprocessID, selected, sessionID)
}

// CancelLiveSelection closes a live picker without a pick. Nothing else changes: the session keeps
// awaiting the pick (ReopenLiveSelection, next app start) until StopLiveWaiting or the server's
// selection window ends. It never touches the auto-upload picker's state.
func (a *App) CancelLiveSelection(sessionID string) {
	if c := a.liveController(); c != nil {
		c.logf("INFO", sessionID, "raid pick closed without a choice: still awaiting it")
	}
}

// EndLiveSession is "End live session" (spec §5.1a #14). Without force and before the game's
// logout write was seen, it only returns the warning to confirm.
func (a *App) EndLiveSession(force bool) (LiveEndResult, error) {
	c := a.liveController()
	if c == nil {
		return LiveEndResult{}, fmt.Errorf("no live session is open")
	}
	res := c.requestEnd(force)
	if !res.Ended && !res.NeedsConfirm {
		return res, fmt.Errorf("no live session is open")
	}
	return res, nil
}

// OpenLivePage opens the current (or last) session's live page in the browser.
func (a *App) OpenLivePage() error {
	url := liveStatusViewerURL(a.GetLiveStatus())
	if url == "" || a.ctx == nil {
		return fmt.Errorf("no live page to open")
	}
	liveBrowserOpenURL(a.ctx, url)
	return nil
}

// EndOtherLiveSession is "End the other session and start here": after a USER_HAS_SESSION
// refusal, ends this account's session on another PC (sessionID from LiveStatus.otherSessionId)
// and starts here. The UI confirms first.
func (a *App) EndOtherLiveSession(sessionID string) error {
	c := a.liveController()
	if c == nil {
		return fmt.Errorf("live logging is not running")
	}
	return c.endOtherSession(context.Background(), sessionID)
}

// RefreshLiveStream re-reads the profile's Twitch notice (the Live screen opened). nil = nothing
// to show (unknown, an older server, or live logging not running).
func (a *App) RefreshLiveStream() (*LiveStreamInfo, error) {
	c := a.liveController()
	if c == nil {
		return nil, nil
	}
	return c.refreshStream(context.Background(), c.now())
}

// OpenLiveProfilePage opens the profile page from the Twitch notice (the server's link only).
func (a *App) OpenLiveProfilePage() error {
	c := a.liveController()
	if c == nil || a.ctx == nil {
		return fmt.Errorf("no profile page to open")
	}
	c.mu.Lock()
	st := c.stream
	c.mu.Unlock()
	if st == nil || st.ProfileURL == "" {
		return fmt.Errorf("no profile page to open")
	}
	liveBrowserOpenURL(a.ctx, st.ProfileURL)
	return nil
}

// liveStatusViewerURL is the live page OpenLivePage opens: the open session's, else the last
// handoff's. Empty = nothing to open (the tray item is disabled then).
func liveStatusViewerURL(s LiveStatus) string {
	if s.ViewerURL != "" {
		return s.ViewerURL
	}
	if len(s.Handoffs) > 0 {
		return s.Handoffs[len(s.Handoffs)-1].ViewerURL
	}
	return ""
}

// liveSelectionSession reads the live marker the instance picker hands back as stagingPath.
func liveSelectionSession(stagingPath string) (string, bool) {
	if !strings.HasPrefix(stagingPath, liveSelectionMarker) {
		return "", false
	}
	return strings.TrimPrefix(stagingPath, liveSelectionMarker), true
}

// enqueueLiveSelection queues the raids picked for a live session (no staging file, no tail move:
// the handoff moves the tail when the session is FINALIZED).
func (a *App) enqueueLiveSelection(preprocessID int, selected []Instance, sessionID string) (string, error) {
	a.uploadSources.Store(preprocessID, uploadSource{Source: historySourceAuto, ServerName: a.liveConfig().server})
	result, err := a.EnqueueJobs(preprocessID, selected, false)
	if err != nil {
		return result, err
	}
	if c := a.liveController(); c != nil {
		c.selectionQueued(sessionID)
	}
	a.startJobMonitor(preprocessID, nil, "")
	return result, nil
}
