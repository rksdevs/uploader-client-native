package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type recordedReq struct {
	Method, Path, Token string
	Body                map[string]any
}

// fakeSite serves the three guild endpoints and records what it was sent.
type fakeSite struct {
	mu       sync.Mutex
	reqs     []recordedReq
	handlers map[string]func(w http.ResponseWriter, body map[string]any)
}

func newFakeSite(t *testing.T) (*fakeSite, *httptest.Server) {
	f := &fakeSite{handlers: map[string]func(http.ResponseWriter, map[string]any){}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.reqs = append(f.reqs, recordedReq{r.Method, r.URL.Path, r.Header.Get("X-API-Token"), body})
		h := f.handlers[r.Method+" "+r.URL.Path]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if h == nil {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"message":"nope"}`))
			return
		}
		h(w, body)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func reply(status int, body string) func(http.ResponseWriter, map[string]any) {
	return func(w http.ResponseWriter, _ map[string]any) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func (f *fakeSite) count(method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.reqs {
		if r.Method == method && r.Path == path {
			n++
		}
	}
	return n
}

const dryRunOK = `{
	"validation": {"guildNameMatch": true, "realmMatch": true},
	"rankDefinitions": [{"rankIndex":0,"name":"Guild Master"}],
	"defaultRankMapping": {"0":"GM","1":"CO_GM"},
	"diff": {
		"new": [{"name":"Aa","rankIndex":1,"rankName":"Raider","class":"Mage","level":80}],
		"updated": [{"name":"Bb","rankIndex":1,"rankName":"Raider","class":"Mage","level":80,"previousRankName":"Trial","wasMarkedLeft":false}],
		"existing": [{"name":"Cc","rankIndex":1,"rankName":"Raider"}],
		"departed": [{"guildPlayerId":41,"playerId":9,"name":"Gone","membershipSource":"ADDON_IMPORT"},{"guildPlayerId":42,"playerId":10,"name":"Gone2","membershipSource":"MANUAL"}]
	},
	"summary": {"new":1,"updated":1,"existing":1,"departed":2,"total":3}
}`

func guildTestApp(t *testing.T, srv *httptest.Server) (*App, string) {
	wow := t.TempDir()
	writeSV(t, wow, "ACC", savedVars(`["guildExport"] = `+exportLua("Alpha", "Onyxia", testNowUnix(), "Aa", "Bb", "Cc")+`,`))
	a := &App{apiBaseURL: srv.URL, config: Config{WowDirectory: wow, ApiToken: "wlds_test"}, sessionLoaded: true}
	_, exports := scanGuildExports(wow, testNow)
	return a, exports[0].info.ID
}

func testNowUnix() int64 { return testNow.Unix() - 3600 }

func TestPreviewThenApplySendsTheSamePayload(t *testing.T) {
	site, srv := newFakeSite(t)
	site.handlers["POST /api/guilds/7/roster-sync/dry-run"] = reply(200, dryRunOK)
	site.handlers["POST /api/guilds/7/roster-sync/apply"] = reply(200, `{"message":"applied","newAdded":1,"updated":2,"skipped":0,"markedLeft":0}`)
	a, id := guildTestApp(t, srv)

	preview := a.PreviewGuildRoster(id, 7)
	if preview.Status != "ok" || preview.Summary.New != 1 || preview.Summary.Departed != 2 || !preview.GuildNameMatch {
		t.Fatalf("preview = %+v", preview)
	}
	if len(preview.New) != 1 || preview.Updated[0].PreviousRankName != "Trial" || preview.Departed[0].Name != "Gone" {
		t.Fatalf("lists = %+v", preview)
	}

	result := a.ApplyGuildRoster(id, 7, false)
	if result.Status != "ok" || result.NewAdded != 1 || result.Updated != 2 || result.Message != "applied" {
		t.Fatalf("apply = %+v", result)
	}

	site.mu.Lock()
	defer site.mu.Unlock()
	dry, apply := site.reqs[0], site.reqs[1]
	if dry.Token != "wlds_test" || apply.Token != "wlds_test" {
		t.Fatalf("X-API-Token not sent: %q %q", dry.Token, apply.Token)
	}
	dryPayload, _ := json.Marshal(dry.Body["payload"])
	applyPayload, _ := json.Marshal(apply.Body["payload"])
	if string(dryPayload) != string(applyPayload) {
		t.Fatalf("apply must send exactly what was previewed\n%s\n%s", dryPayload, applyPayload)
	}
	payload := dry.Body["payload"].(map[string]any)
	for _, key := range []string{"schemaVersion", "exportedAt", "guildName", "realm", "memberCount", "ranks", "roster"} {
		if _, ok := payload[key]; !ok {
			t.Errorf("payload missing %q", key)
		}
	}
	member := payload["roster"].([]any)[0].(map[string]any)
	for _, key := range []string{"name", "rankName", "rankIndex", "level", "class", "zone", "publicNote", "officerNote", "online"} {
		if _, ok := member[key]; !ok {
			t.Errorf("roster member missing %q", key)
		}
	}
	if payload["realm"] != "Onyxia" || payload["guildName"] != "Alpha" || payload["memberCount"] != 3.0 {
		t.Fatalf("payload = %v", payload)
	}
	mapping := apply.Body["rankMapping"].(map[string]any)
	if mapping["0"] != "GM" || mapping["1"] != "CO_GM" {
		t.Fatalf("rankMapping = %v", mapping)
	}
	if ids := apply.Body["markLeftPlayerIds"].([]any); len(ids) != 0 {
		t.Fatalf("departed members must not be marked unless asked: %v", ids)
	}
}

func TestApplyCanMarkDepartedMembers(t *testing.T) {
	site, srv := newFakeSite(t)
	site.handlers["POST /api/guilds/7/roster-sync/dry-run"] = reply(200, dryRunOK)
	site.handlers["POST /api/guilds/7/roster-sync/apply"] = reply(200, `{"message":"ok","markedLeft":2}`)
	a, id := guildTestApp(t, srv)
	a.PreviewGuildRoster(id, 7)
	if r := a.ApplyGuildRoster(id, 7, true); r.Status != "ok" || r.MarkedLeft != 2 {
		t.Fatalf("apply = %+v", r)
	}
	site.mu.Lock()
	defer site.mu.Unlock()
	ids := site.reqs[1].Body["markLeftPlayerIds"].([]any)
	if len(ids) != 2 || ids[0] != 41.0 || ids[1] != 42.0 {
		t.Fatalf("ids = %v", ids)
	}
}

func TestApplyRequiresAMatchingPreview(t *testing.T) {
	site, srv := newFakeSite(t)
	site.handlers["POST /api/guilds/7/roster-sync/dry-run"] = reply(200, dryRunOK)
	site.handlers["POST /api/guilds/7/roster-sync/apply"] = reply(200, `{"message":"ok"}`)
	a, id := guildTestApp(t, srv)

	if r := a.ApplyGuildRoster(id, 7, false); r.Status != "preview_required" {
		t.Fatalf("no preview yet: %+v", r)
	}
	a.PreviewGuildRoster(id, 7)
	if r := a.ApplyGuildRoster(id, 8, false); r.Status != "preview_required" {
		t.Fatalf("other guild: %+v", r)
	}
	a.PreviewGuildRoster(id, 7)
	if r := a.ApplyGuildRoster("someotherexport", 7, false); r.Status != "preview_required" {
		t.Fatalf("other export: %+v", r)
	}
	a.PreviewGuildRoster(id, 7)
	if r := a.ApplyGuildRoster(id, 7, false); r.Status != "ok" {
		t.Fatalf("matching: %+v", r)
	}
	if r := a.ApplyGuildRoster(id, 7, false); r.Status != "preview_required" {
		t.Fatalf("a preview is good for one apply: %+v", r)
	}
	if n := site.count("POST", "/api/guilds/7/roster-sync/apply"); n != 1 {
		t.Fatalf("apply reached the server %d times", n)
	}
}

func TestFailedApplyKeepsThePreviewForRetry(t *testing.T) {
	site, srv := newFakeSite(t)
	site.handlers["POST /api/guilds/7/roster-sync/dry-run"] = reply(200, dryRunOK)
	site.handlers["POST /api/guilds/7/roster-sync/apply"] = reply(500, `{"message":"Failed to apply roster sync."}`)
	a, id := guildTestApp(t, srv)
	a.PreviewGuildRoster(id, 7)
	if r := a.ApplyGuildRoster(id, 7, false); r.Status != "error" {
		t.Fatalf("apply = %+v", r)
	}
	if r := a.ApplyGuildRoster(id, 7, false); r.Status != "error" {
		t.Fatalf("retry should reach the server again: %+v", r)
	}
	if n := site.count("POST", "/api/guilds/7/roster-sync/apply"); n != 2 {
		t.Fatalf("attempts = %d", n)
	}
}

func TestPreviewErrorStates(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantStatus string
		wantMsg    string
	}{
		{"unauthorized", 401, `{"message":"Invalid or expired token"}`, "unauthorized", "Sign in"},
		{"forbidden", 403, `{"message":"Only guild owner or staff can sync the roster."}`, "forbidden", "Only guild owner or staff"},
		{"realm mismatch", 400, `{"message":"Server mismatch: this guild is on \"Warmane_Icecrown\" but the export realm is \"Onyxia\".","code":"REALM_MISMATCH"}`, "realm_mismatch", "Server mismatch"},
		{"bad payload", 400, `{"message":"Missing realm."}`, "error", "Missing realm."},
		{"server error", 500, `{"message":"Failed to compute roster diff."}`, "error", "server had a problem"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			site, srv := newFakeSite(t)
			site.handlers["POST /api/guilds/7/roster-sync/dry-run"] = reply(c.status, c.body)
			a, id := guildTestApp(t, srv)
			p := a.PreviewGuildRoster(id, 7)
			if p.Status != c.wantStatus || !strings.Contains(p.Message, c.wantMsg) {
				t.Fatalf("preview = %+v", p)
			}
			if r := a.ApplyGuildRoster(id, 7, false); r.Status != "preview_required" {
				t.Fatalf("a failed preview must not allow apply: %+v", r)
			}
			if site.count("POST", "/api/guilds/7/roster-sync/apply") != 0 {
				t.Fatal("apply reached the server")
			}
		})
	}
}

func TestPreviewWithoutSignInOrExport(t *testing.T) {
	site, srv := newFakeSite(t)
	a, id := guildTestApp(t, srv)
	a.config.ApiToken = ""
	if p := a.PreviewGuildRoster(id, 7); p.Status != "unauthorized" {
		t.Fatalf("preview = %+v", p)
	}
	a.config.ApiToken = "wlds_test"
	if p := a.PreviewGuildRoster("deadbeef", 7); p.Status != "export_missing" {
		t.Fatalf("preview = %+v", p)
	}
	if len(site.reqs) != 0 {
		t.Fatalf("nothing should reach the server, got %d requests", len(site.reqs))
	}
}

func TestPreviewCapsLongLists(t *testing.T) {
	var entries []string
	for i := 0; i < guildListCap+25; i++ {
		entries = append(entries, `{"name":"P`+strings.Repeat("x", 1)+`","rankName":"R","class":"Mage","level":80}`)
	}
	body := `{"validation":{"guildNameMatch":true},"defaultRankMapping":{},"diff":{"new":[` + strings.Join(entries, ",") + `],"updated":[],"existing":[],"departed":[]},"summary":{"new":225,"updated":0,"existing":0,"departed":0,"total":225}}`
	site, srv := newFakeSite(t)
	site.handlers["POST /api/guilds/7/roster-sync/dry-run"] = reply(200, body)
	a, id := guildTestApp(t, srv)
	p := a.PreviewGuildRoster(id, 7)
	if len(p.New) != guildListCap || !p.Truncated || p.Summary.New != guildListCap+25 {
		t.Fatalf("len=%d truncated=%v summary=%+v", len(p.New), p.Truncated, p.Summary)
	}
}

func TestListMyGuilds(t *testing.T) {
	site, srv := newFakeSite(t)
	site.handlers["GET /api/guilds"] = reply(200, `[
		{"id":1,"name":"Other","serverName":"Warmane_Icecrown","ownerUserId":3,"apiToken":"secret","owner":{"id":3}},
		{"id":2,"name":"Alpha","serverName":"Warmane_Onyxia","ownerUserId":3}
	]`)
	a, _ := guildTestApp(t, srv)
	res := a.ListMyGuilds("Onyxia", "Alpha")
	if res.Status != "ok" || len(res.Guilds) != 2 || res.Guilds[0].ID != 2 || !res.Guilds[0].RealmMatch || !res.Guilds[0].NameMatch || res.Guilds[1].RealmMatch {
		t.Fatalf("res = %+v", res)
	}
	site.mu.Lock()
	defer site.mu.Unlock()
	if site.reqs[0].Token != "wlds_test" {
		t.Fatal("token not sent")
	}
}

func TestListMyGuildsErrors(t *testing.T) {
	site, srv := newFakeSite(t)
	site.handlers["GET /api/guilds"] = reply(401, `{"message":"Invalid or expired token"}`)
	a, _ := guildTestApp(t, srv)
	if res := a.ListMyGuilds("Onyxia", "Alpha"); res.Status != "unauthorized" || len(res.Guilds) != 0 {
		t.Fatalf("res = %+v", res)
	}
	a.config.ApiToken = ""
	before := len(site.reqs)
	if res := a.ListMyGuilds("Onyxia", "Alpha"); res.Status != "unauthorized" || len(site.reqs) != before {
		t.Fatalf("signed-out must not call the server: %+v", res)
	}
	srv.Close()
	a.config.ApiToken = "wlds_test"
	if res := a.ListMyGuilds("Onyxia", "Alpha"); res.Status != "error" || res.Message == "" {
		t.Fatalf("unreachable: %+v", res)
	}
}

func TestGuildAPIRejectsNonJSONSuccess(t *testing.T) {
	site, srv := newFakeSite(t)
	site.handlers["GET /api/guilds"] = reply(200, `<html>proxy page</html>`)
	api := &guildAPI{baseURL: srv.URL, client: srv.Client()}
	if _, err := api.listGuilds(); err == nil {
		t.Fatal("expected an error for a non-JSON reply")
	}
}
