package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTP client for live logging (docs/live-logging-plan.md WP-N2 / WP-U2).
//
// Two kinds of calls, both on the uploader's own API base:
//   - the gateway's uploader API under /api/v5/uploader/live (config, sessions, token, end,
//     status), authenticated with the account's X-API-Token (personal token or desktop login);
//   - ingest and heartbeat under /api/v5/uploader/live/ingest/{id}, which nginx sends straight to
//     live_service. They carry only the short-lived X-Live-Token, never the account token.
//
// Every non-2xx answer becomes a *liveHTTPError carrying the body's `code`; callers branch on the
// code, not only the status (live_service ingest.go and liveSessionHandlers.js).

const (
	liveAPIPrefix        = "/api/v5/uploader/live"
	liveIngestPathPrefix = "/api/v5/uploader/live/ingest/"
	liveGatewayTimeout   = 20 * time.Second
	liveIngestTimeout    = 60 * time.Second
	liveHeartbeatTimeout = 15 * time.Second
	liveMaxAnswerBytes   = 1 << 20
)

// liveHTTPError is a non-2xx answer.
type liveHTTPError struct {
	Status     int
	Code       string
	Message    string
	Expected   *int64 // 409 OFFSET_GAP / OFFSET_OVERLAP: the server's ack
	SessionID  string // create 409 DEVICE_HAS_SESSION for another realm of this account
	SessionSt  string // 410 SESSION_ENDED: the session's status
	RetryAfter time.Duration
}

func (e *liveHTTPError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

// asLiveHTTPError returns the HTTP error inside err, or nil for a network error.
func asLiveHTTPError(err error) *liveHTTPError {
	var he *liveHTTPError
	if errors.As(err, &he) {
		return he
	}
	return nil
}

// liveSessionView is shapeSessionForUploader (server/services/liveSessions/liveSessionShape.js).
type liveSessionView struct {
	ID           string `json:"id"`
	ServerName   string `json:"serverName"`
	Status       string `json:"status"`
	Ended        bool   `json:"ended"`
	StartedAt    string `json:"startedAt"`
	EndedAt      string `json:"endedAt"`
	EndReason    string `json:"endReason"`
	FinalLogIDs  []int  `json:"finalLogIds"`
	StartOffset  int64  `json:"startOffset"`
	AckedOffset  int64  `json:"ackedOffset"`
	PreprocessID int    `json:"preprocessId"`
	LastError    string `json:"lastError"`
	// FinalizeOutcome: "QUEUED" (one raid, jobs queued: watch them), "AWAITING_SELECTION" (the
	// player picks the raids) or null (not decided yet). Absent on gateways older than the field.
	FinalizeOutcome liveOptString `json:"finalizeOutcome"`
}

// liveOptString tells a JSON string or null (Present) from an absent field (zero value).
type liveOptString struct {
	Present bool
	Value   string
}

func (o *liveOptString) UnmarshalJSON(b []byte) error {
	o.Present = true
	if string(b) == "null" {
		o.Value = ""
		return nil
	}
	return json.Unmarshal(b, &o.Value)
}

func (o liveOptString) MarshalJSON() ([]byte, error) {
	if !o.Present || o.Value == "" {
		return []byte("null"), nil
	}
	return json.Marshal(o.Value)
}

type liveConfigAnswer struct {
	Enabled bool  `json:"enabled"`
	Allowed *bool `json:"allowed"`
	// Stream: the account's Twitch notice (gateways from 2026-12-09; nil from older ones, and for
	// accounts that may not broadcast). See liveStreamNotice.
	Stream *LiveStreamInfo `json:"stream"`
}

// LiveStreamInfo is GET /config `stream` (liveListing.js uploaderStreamStatus): whether the
// profile's Twitch name is a channel the live page can embed. Broadcasting never depends on it.
type LiveStreamInfo struct {
	Status     string `json:"status"` // ok | missing | invalid
	Channel    string `json:"channel,omitempty"`
	ProfileURL string `json:"profileUrl,omitempty"`
}

// liveStreamNotice keeps only a well-formed answer: a known status, and a profile link that is a
// plain http(s) URL (the button opens it in the browser). Anything else is nil: no notice.
func liveStreamNotice(in *LiveStreamInfo) *LiveStreamInfo {
	if in == nil {
		return nil
	}
	out := LiveStreamInfo{Status: strings.TrimSpace(in.Status)}
	switch out.Status {
	case "ok":
		out.Channel = strings.TrimSpace(in.Channel)
	case "missing", "invalid":
	default:
		return nil
	}
	if u, err := url.Parse(strings.TrimSpace(in.ProfileURL)); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
		out.ProfileURL = u.String()
	}
	return &out
}

type liveCreateRequest struct {
	ServerName        string `json:"serverName"`
	DeviceID          string `json:"deviceId"`
	SourceFingerprint string `json:"sourceFingerprint,omitempty"`
	StartOffset       int64  `json:"startOffset"`
	UTCOffsetMinutes  int    `json:"utcOffsetMinutes"`
}

type liveCreateAnswer struct {
	SessionID   string           `json:"sessionId"`
	IngestToken string           `json:"ingestToken"`
	ViewerURL   string           `json:"viewerUrl"`
	ExpiresAt   string           `json:"expiresAt"`
	Resumed     bool             `json:"resumed"`
	Session     *liveSessionView `json:"session"`
}

type liveTokenAnswer struct {
	IngestToken string `json:"ingestToken"`
	ExpiresAt   string `json:"expiresAt"`
}

type liveStatusAnswer struct {
	Session *liveSessionView `json:"session"`
	Source  string           `json:"source"`
	Gone    bool             `json:"gone"`
	Code    string           `json:"code"`
}

// liveAck is live_service's ingest / heartbeat answer.
type liveAck struct {
	AckedOffset int64  `json:"ackedOffset"`
	Status      string `json:"status"`
}

// liveAPI talks to the gateway and (through nginx) to live_service.
type liveAPI struct {
	base     string        // the uploader's API base, e.g. https://wow-logs.co.in
	apiToken func() string // account credential for gateway calls
	http     *http.Client  // per-call timeouts come from the context
	now      func() time.Time
}

func newLiveAPI(base string, apiToken func() string, now func() time.Time) *liveAPI {
	return &liveAPI{base: strings.TrimRight(base, "/"), apiToken: apiToken, http: &http.Client{}, now: now}
}

func (c *liveAPI) do(ctx context.Context, timeout time.Duration, method, path string, hdr map[string]string, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	setNativeUploaderAPIHeaders(req)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, liveMaxAnswerBytes))
	if resp.StatusCode/100 != 2 {
		var b struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Error     string `json:"error"`
			Expected  *int64 `json:"expected"`
			SessionID string `json:"sessionId"`
			Status    string `json:"status"`
		}
		_ = json.Unmarshal(data, &b)
		msg := strings.TrimSpace(b.Message)
		if msg == "" {
			msg = strings.TrimSpace(b.Error)
		}
		return &liveHTTPError{
			Status: resp.StatusCode, Code: b.Code, Message: msg, Expected: b.Expected,
			SessionID: b.SessionID, SessionSt: b.Status,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), c.now()),
		}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("live: bad answer from %s: %w", path, err)
		}
	}
	return nil
}

func (c *liveAPI) gatewayHeaders() map[string]string {
	return map[string]string{"X-API-Token": c.apiToken(), "Content-Type": "application/json"}
}

func (c *liveAPI) gateway(ctx context.Context, method, path string, body any, out any) error {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return err
		}
	}
	return c.do(ctx, liveGatewayTimeout, method, liveAPIPrefix+path, c.gatewayHeaders(), data, out)
}

// Config is GET /config. With the flag off the route does not exist (Express's HTML 404): any
// 404 reads as "disabled", as WP-N2 says.
func (c *liveAPI) Config(ctx context.Context) (liveConfigAnswer, error) {
	var out liveConfigAnswer
	err := c.gateway(ctx, http.MethodGet, "/config", nil, &out)
	if he := asLiveHTTPError(err); he != nil && he.Status == http.StatusNotFound {
		return liveConfigAnswer{}, nil
	}
	return out, err
}

// Create is POST /sessions: 201 new, 200 with resumed:true for this device's open session.
func (c *liveAPI) Create(ctx context.Context, r liveCreateRequest) (liveCreateAnswer, error) {
	var out liveCreateAnswer
	if err := c.gateway(ctx, http.MethodPost, "/sessions", r, &out); err != nil {
		return out, err
	}
	if out.SessionID == "" || out.IngestToken == "" {
		return out, errors.New("live: create answered without a session id or token")
	}
	return out, nil
}

// RenewToken is POST /sessions/:id/token.
func (c *liveAPI) RenewToken(ctx context.Context, id string) (liveTokenAnswer, error) {
	var out liveTokenAnswer
	if err := c.gateway(ctx, http.MethodPost, "/sessions/"+id+"/token", map[string]any{}, &out); err != nil {
		return out, err
	}
	if out.IngestToken == "" {
		return out, errors.New("live: token renewal answered without a token")
	}
	return out, nil
}

// End is POST /sessions/:id/end {reason, force}.
func (c *liveAPI) End(ctx context.Context, id, reason string, force bool) (liveSessionView, error) {
	var out struct {
		Session *liveSessionView `json:"session"`
	}
	err := c.gateway(ctx, http.MethodPost, "/sessions/"+id+"/end", map[string]any{"reason": reason, "force": force}, &out)
	if err != nil || out.Session == nil {
		return liveSessionView{}, err
	}
	return *out.Session, nil
}

// Status is GET /sessions/:id/status, the resume check (the gateway passes contact=1 to
// live_service, so it counts as uploader contact, LL-D17).
func (c *liveAPI) Status(ctx context.Context, id string) (liveStatusAnswer, error) {
	var out liveStatusAnswer
	if err := c.gateway(ctx, http.MethodGet, "/sessions/"+id+"/status", nil, &out); err != nil {
		return out, err
	}
	if out.Session == nil {
		return out, errors.New("live: status answered without a session")
	}
	return out, nil
}

// PostChunk sends one chunk to live_service (ingest.go handleIngest).
func (c *liveAPI) PostChunk(ctx context.Context, id, token string, ch LiveChunk) (liveAck, error) {
	hdr := ch.Headers()
	hdr["X-Live-Token"] = token
	var out liveAck
	err := c.do(ctx, liveIngestTimeout, http.MethodPost, liveIngestPathPrefix+id, hdr, ch.Gzip, &out)
	return out, err
}

// Heartbeat is POST …/ingest/{id}/heartbeat (LL-D17): no body, same answers as ingest.
func (c *liveAPI) Heartbeat(ctx context.Context, id, token string) (liveAck, error) {
	var out liveAck
	err := c.do(ctx, liveHeartbeatTimeout, http.MethodPost, liveIngestPathPrefix+id+"/heartbeat", map[string]string{"X-Live-Token": token}, nil, &out)
	return out, err
}

// AutoUploadVerify is GET /api/v5/uploader/auto-upload-verify: premium:true means the auto-upload
// fallback works for this account (testers also get liveTester:true, WP-N4). Never /me isPremium.
// Any refusal reads as "not premium"; only a network failure is an error.
func (c *liveAPI) AutoUploadVerify(ctx context.Context, deviceID string) (premium, tester bool, err error) {
	var out struct {
		Premium    bool `json:"premium"`
		LiveTester bool `json:"liveTester"`
	}
	hdr := c.gatewayHeaders()
	hdr["X-Device-Id"] = deviceID
	err = c.do(ctx, liveGatewayTimeout, http.MethodGet, "/api/v5/uploader/auto-upload-verify", hdr, nil, &out)
	if he := asLiveHTTPError(err); he != nil {
		return false, false, nil // answered, not premium
	}
	return out.Premium, out.LiveTester, err
}

// Instances reads a preprocess's raids (GET /api/v5/uploader/preprocess-status/:id), for the
// instance picker of a session that ended AWAITING_SELECTION.
func (c *liveAPI) Instances(ctx context.Context, preprocessID int) ([]Instance, bool, error) {
	var out struct {
		Instances                  []Instance `json:"instances"`
		HasMultipleDetectedServers bool       `json:"hasMultipleDetectedServers"`
	}
	err := c.do(ctx, liveGatewayTimeout, http.MethodGet, fmt.Sprintf("/api/v5/uploader/preprocess-status/%d", preprocessID), c.gatewayHeaders(), nil, &out)
	return out.Instances, out.HasMultipleDetectedServers, err
}

// parseLiveExpiry reads the gateway's ISO `expiresAt`; unknown → one hour (a 401 renews anyway).
func parseLiveExpiry(s string, now time.Time) int64 {
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s)); err == nil {
		return t.Unix()
	}
	return now.Add(time.Hour).Unix()
}
