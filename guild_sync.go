package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Roster sync against the site's existing endpoints (same ones the web paste wizard uses):
//
//	GET  /api/guilds                                  guilds the signed-in user owns or belongs to
//	POST /api/guilds/:id/roster-sync/dry-run          { payload }
//	POST /api/guilds/:id/roster-sync/apply            { payload, rankMapping, markLeftPlayerIds }
//
// Auth is the uploader's desktop session in X-API-Token (setAPIHeaders); the gateway accepts it on
// exactly these routes. Nothing is sent until the user presses Preview, and Apply only works on a
// payload that was previewed (so the user confirms exactly what the server saw).

const (
	guildRespCap      = 16 << 20
	guildListCap      = 200 // rows per section sent to the screen; the summary has the full counts
	guildPreviewTTL   = 30 * time.Minute
	guildRequestLimit = 60 * time.Second
)

// guildAPI is the HTTP side, separate from App so tests can point it at httptest.
type guildAPI struct {
	baseURL    string
	client     *http.Client
	setHeaders func(*http.Request)
}

func (g *guildAPI) do(method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, strings.TrimRight(g.baseURL, "/")+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if g.setHeaders != nil {
		g.setHeaders(req)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach the server: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, guildRespCap))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newAPIError(resp.StatusCode, resp.Status, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("unexpected reply from the server: %w", err)
	}
	return nil
}

type rosterDiffEntry struct {
	GuildPlayerID    int     `json:"guildPlayerId"`
	Name             string  `json:"name"`
	RankIndex        int     `json:"rankIndex"`
	RankName         string  `json:"rankName"`
	Class            string  `json:"class"`
	Level            int     `json:"level"`
	PreviousRankName *string `json:"previousRankName"`
	WasMarkedLeft    bool    `json:"wasMarkedLeft"`
}

type rosterDryRunResponse struct {
	Validation struct {
		GuildNameMatch bool `json:"guildNameMatch"`
		RealmMatch     bool `json:"realmMatch"`
	} `json:"validation"`
	DefaultRankMapping map[string]string `json:"defaultRankMapping"`
	Diff               struct {
		New      []rosterDiffEntry `json:"new"`
		Updated  []rosterDiffEntry `json:"updated"`
		Existing []rosterDiffEntry `json:"existing"`
		Departed []rosterDiffEntry `json:"departed"`
	} `json:"diff"`
	Summary struct {
		New      int `json:"new"`
		Updated  int `json:"updated"`
		Existing int `json:"existing"`
		Departed int `json:"departed"`
		Total    int `json:"total"`
	} `json:"summary"`
}

type rosterApplyRequest struct {
	Payload           guildExportPayload `json:"payload"`
	RankMapping       map[string]string  `json:"rankMapping"`
	MarkLeftPlayerIDs []int              `json:"markLeftPlayerIds"`
}

type rosterApplyResponse struct {
	Message    string `json:"message"`
	NewAdded   int    `json:"newAdded"`
	Updated    int    `json:"updated"`
	Skipped    int    `json:"skipped"`
	MarkedLeft int    `json:"markedLeft"`
}

type siteGuild struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	ServerName string `json:"serverName"`
	OwnerID    int    `json:"ownerUserId"`
}

func (g *guildAPI) listGuilds() ([]siteGuild, error) {
	var guilds []siteGuild
	if err := g.do(http.MethodGet, "/api/guilds", nil, &guilds); err != nil {
		return nil, err
	}
	return guilds, nil
}

func (g *guildAPI) dryRun(guildID int, payload guildExportPayload) (*rosterDryRunResponse, error) {
	var out rosterDryRunResponse
	body := struct {
		Payload guildExportPayload `json:"payload"`
	}{payload}
	if err := g.do(http.MethodPost, "/api/guilds/"+strconv.Itoa(guildID)+"/roster-sync/dry-run", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (g *guildAPI) apply(guildID int, req rosterApplyRequest) (*rosterApplyResponse, error) {
	var out rosterApplyResponse
	if err := g.do(http.MethodPost, "/api/guilds/"+strconv.Itoa(guildID)+"/roster-sync/apply", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// guildErrorStatus maps a failure to the screen's state: unauthorized, forbidden, realm_mismatch, error.
func guildErrorStatus(err error) (status, message, code string) {
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Status == http.StatusUnauthorized:
			return "unauthorized", "Sign in with your wow-logs account (Settings) to sync a guild roster.", ""
		case apiErr.Status == http.StatusForbidden:
			return "forbidden", apiErr.Message, apiErr.Code
		case apiErr.Code == "REALM_MISMATCH":
			return "realm_mismatch", apiErr.Message, apiErr.Code
		case apiErr.Status >= 500:
			return "error", "The server had a problem. Try again in a moment.", apiErr.Code
		}
		return "error", apiErr.Message, apiErr.Code
	}
	return "error", err.Error(), ""
}

// --- what the screen sees ---

// SiteGuildOption is one guild the signed-in user belongs to.
type SiteGuildOption struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	ServerName string `json:"serverName"`
	RealmMatch bool   `json:"realmMatch"`
	NameMatch  bool   `json:"nameMatch"`
}

type MyGuildsResult struct {
	Status  string            `json:"status"` // ok, unauthorized, error
	Message string            `json:"message,omitempty"`
	Guilds  []SiteGuildOption `json:"guilds"`
}

type GuildRosterChange struct {
	Name             string `json:"name"`
	Class            string `json:"class,omitempty"`
	Level            int    `json:"level,omitempty"`
	RankName         string `json:"rankName,omitempty"`
	PreviousRankName string `json:"previousRankName,omitempty"`
	WasMarkedLeft    bool   `json:"wasMarkedLeft,omitempty"`
}

type GuildRosterSummary struct {
	New      int `json:"new"`
	Updated  int `json:"updated"`
	Existing int `json:"existing"`
	Departed int `json:"departed"`
	Total    int `json:"total"`
}

type GuildRosterPreview struct {
	// Status: ok, unauthorized, forbidden, realm_mismatch, export_missing, error.
	Status         string              `json:"status"`
	Message        string              `json:"message,omitempty"`
	Code           string              `json:"code,omitempty"`
	ExportID       string              `json:"exportId"`
	GuildID        int                 `json:"guildId"`
	GuildNameMatch bool                `json:"guildNameMatch"`
	Summary        GuildRosterSummary  `json:"summary"`
	New            []GuildRosterChange `json:"new"`
	Updated        []GuildRosterChange `json:"updated"`
	Departed       []GuildRosterChange `json:"departed"`
	Truncated      bool                `json:"truncated"`
}

type GuildRosterApplyResult struct {
	// Status: ok, preview_required, unauthorized, forbidden, realm_mismatch, error.
	Status     string `json:"status"`
	Message    string `json:"message,omitempty"`
	NewAdded   int    `json:"newAdded"`
	Updated    int    `json:"updated"`
	Skipped    int    `json:"skipped"`
	MarkedLeft int    `json:"markedLeft"`
}

// pendingGuildPreview is what Apply sends: the exact payload the server previewed.
type pendingGuildPreview struct {
	exportID    string
	guildID     int
	payload     guildExportPayload
	rankMapping map[string]string
	departedIDs []int
	previewedAt time.Time
}

type guildSyncState struct {
	mu      sync.Mutex
	pending *pendingGuildPreview
}

func (a *App) guildAPI() *guildAPI {
	return &guildAPI{
		baseURL:    a.apiBaseURL,
		client:     &http.Client{Timeout: guildRequestLimit},
		setHeaders: a.setAPIHeaders,
	}
}

// ScanGuildExports looks for guild exports in the WoW folder's SavedVariables (read only).
func (a *App) ScanGuildExports() GuildExportScan {
	scan, _ := scanGuildExports(a.config.WowDirectory, time.Now())
	return scan
}

// ListMyGuilds returns the site guilds the user belongs to; ones on the export's realm are flagged.
// Whether the user may actually sync a guild is decided by the server on Preview.
func (a *App) ListMyGuilds(exportRealm, exportGuild string) MyGuildsResult {
	if a.authToken() == "" {
		return MyGuildsResult{Status: "unauthorized", Message: "Sign in with your wow-logs account (Settings) to sync a guild roster.", Guilds: []SiteGuildOption{}}
	}
	guilds, err := a.guildAPI().listGuilds()
	if err != nil {
		status, message, _ := guildErrorStatus(err)
		return MyGuildsResult{Status: status, Message: message, Guilds: []SiteGuildOption{}}
	}
	return MyGuildsResult{Status: "ok", Guilds: guildOptions(guilds, exportRealm, exportGuild)}
}

func guildOptions(guilds []siteGuild, exportRealm, exportGuild string) []SiteGuildOption {
	out := make([]SiteGuildOption, 0, len(guilds))
	for _, g := range guilds {
		out = append(out, SiteGuildOption{
			ID: g.ID, Name: g.Name, ServerName: g.ServerName,
			RealmMatch: realmMatchesServer(exportRealm, g.ServerName),
			NameMatch:  strings.EqualFold(strings.TrimSpace(g.Name), strings.TrimSpace(exportGuild)),
		})
	}
	// Same realm first, then same name, then alphabetical.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].RealmMatch != out[j].RealmMatch {
			return out[i].RealmMatch
		}
		if out[i].NameMatch != out[j].NameMatch {
			return out[i].NameMatch
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func toChanges(entries []rosterDiffEntry, limit int) ([]GuildRosterChange, bool) {
	truncated := len(entries) > limit
	if truncated {
		entries = entries[:limit]
	}
	out := make([]GuildRosterChange, 0, len(entries))
	for _, e := range entries {
		c := GuildRosterChange{Name: e.Name, Class: e.Class, Level: e.Level, RankName: e.RankName, WasMarkedLeft: e.WasMarkedLeft}
		if e.PreviousRankName != nil {
			c.PreviousRankName = *e.PreviousRankName
		}
		out = append(out, c)
	}
	return out, truncated
}

// PreviewGuildRoster re-reads the export from disk, asks the server for a dry-run and remembers
// exactly what was sent so ApplyGuildRoster can send the same thing.
func (a *App) PreviewGuildRoster(exportID string, guildID int) GuildRosterPreview {
	result := GuildRosterPreview{ExportID: exportID, GuildID: guildID, New: []GuildRosterChange{}, Updated: []GuildRosterChange{}, Departed: []GuildRosterChange{}}
	if a.authToken() == "" {
		result.Status = "unauthorized"
		result.Message = "Sign in with your wow-logs account (Settings) to sync a guild roster."
		return result
	}
	_, exports := scanGuildExports(a.config.WowDirectory, time.Now())
	var chosen *scannedGuildExport
	for i := range exports {
		if exports[i].info.ID == exportID {
			chosen = &exports[i]
			break
		}
	}
	if chosen == nil {
		result.Status = "export_missing"
		result.Message = "That export is no longer in SavedVariables. Refresh and pick it again."
		return result
	}

	a.guildSync.mu.Lock()
	defer a.guildSync.mu.Unlock()
	a.guildSync.pending = nil

	resp, err := a.guildAPI().dryRun(guildID, chosen.payload)
	if err != nil {
		result.Status, result.Message, result.Code = guildErrorStatus(err)
		return result
	}

	truncatedNew, truncatedUpd, truncatedDep := false, false, false
	result.Status = "ok"
	result.GuildNameMatch = resp.Validation.GuildNameMatch
	result.Summary = GuildRosterSummary{resp.Summary.New, resp.Summary.Updated, resp.Summary.Existing, resp.Summary.Departed, resp.Summary.Total}
	result.New, truncatedNew = toChanges(resp.Diff.New, guildListCap)
	result.Updated, truncatedUpd = toChanges(resp.Diff.Updated, guildListCap)
	result.Departed, truncatedDep = toChanges(resp.Diff.Departed, guildListCap)
	result.Truncated = truncatedNew || truncatedUpd || truncatedDep

	departed := make([]int, 0, len(resp.Diff.Departed))
	for _, d := range resp.Diff.Departed {
		if d.GuildPlayerID > 0 {
			departed = append(departed, d.GuildPlayerID)
		}
	}
	a.guildSync.pending = &pendingGuildPreview{
		exportID: exportID, guildID: guildID, payload: chosen.payload,
		rankMapping: resp.DefaultRankMapping, departedIDs: departed, previewedAt: time.Now(),
	}
	return result
}

// ApplyGuildRoster sends the previewed payload for real. markDeparted also marks the members who
// are not in the export as left (off by default, as on the website).
func (a *App) ApplyGuildRoster(exportID string, guildID int, markDeparted bool) GuildRosterApplyResult {
	a.guildSync.mu.Lock()
	defer a.guildSync.mu.Unlock()

	pending := a.guildSync.pending
	if pending == nil || pending.exportID != exportID || pending.guildID != guildID || time.Since(pending.previewedAt) > guildPreviewTTL {
		a.guildSync.pending = nil
		return GuildRosterApplyResult{Status: "preview_required", Message: "Preview the changes again before applying."}
	}

	req := rosterApplyRequest{Payload: pending.payload, RankMapping: pending.rankMapping, MarkLeftPlayerIDs: []int{}}
	if req.RankMapping == nil {
		req.RankMapping = map[string]string{}
	}
	if markDeparted {
		req.MarkLeftPlayerIDs = pending.departedIDs
	}
	resp, err := a.guildAPI().apply(guildID, req)
	if err != nil {
		status, message, _ := guildErrorStatus(err)
		return GuildRosterApplyResult{Status: status, Message: message}
	}
	a.guildSync.pending = nil
	return GuildRosterApplyResult{Status: "ok", Message: resp.Message, NewAdded: resp.NewAdded, Updated: resp.Updated, Skipped: resp.Skipped, MarkedLeft: resp.MarkedLeft}
}
