package main

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Guild roster export (WP-G4): the WowLogsAddon's `/wla exportguild` payload, as saved by WoW into
// SavedVariables, is read here and sent through the site's roster-sync dry-run / apply endpoints.
// The SavedVariables file is only ever read, and only parsed literally (luadata.go).
//
// What the addon stores (WowLogsAddonDB, account-wide SavedVariables):
//
//	guildExports = { ["<realm>|<guild>"] = <payload>, ... }   -- one per guild/realm, latest wins
//	guildExport  = <payload>                                   -- single-slot form, also accepted
//
// <payload> is exactly GuildExport.lua's BuildPayload() (schemaVersion 1): schemaVersion,
// exportedAt (unix seconds), guildName, realm, memberCount, ranks[{rankIndex,name}] and
// roster[{name,rankName,rankIndex,level,class,zone,publicNote,officerNote,online,status}].
// WoW writes SavedVariables only on /reload or logout, so the export timestamp is shown.

const (
	guildExportSchema      = 1
	guildExportStaleDays   = 7
	guildExportMaxRoster   = 20000
	guildExportMaxRanks    = 64
	savedVariablesFileName = "WowLogsAddon.lua"
	savedVariablesDBName   = "WowLogsAddonDB"
)

type guildExportRank struct {
	RankIndex int    `json:"rankIndex"`
	Name      string `json:"name"`
}

type guildExportMember struct {
	Name        string `json:"name"`
	RankName    string `json:"rankName"`
	RankIndex   int    `json:"rankIndex"`
	Level       int    `json:"level"`
	Class       string `json:"class"`
	Zone        string `json:"zone"`
	PublicNote  string `json:"publicNote"`
	OfficerNote string `json:"officerNote"`
	Online      bool   `json:"online"`
	Status      string `json:"status,omitempty"`
}

// guildExportPayload is sent to the site as-is (the web paste flow posts the same JSON).
type guildExportPayload struct {
	SchemaVersion int                 `json:"schemaVersion"`
	ExportedAt    int64               `json:"exportedAt"`
	GuildName     string              `json:"guildName"`
	Realm         string              `json:"realm"`
	MemberCount   int                 `json:"memberCount"`
	Ranks         []guildExportRank   `json:"ranks"`
	Roster        []guildExportMember `json:"roster"`
}

// GuildExportInfo is what the screen shows for one detected export.
type GuildExportInfo struct {
	ID          string `json:"id"`
	Account     string `json:"account"`
	GuildName   string `json:"guildName"`
	Realm       string `json:"realm"`
	ExportedAt  int64  `json:"exportedAt"`
	MemberCount int    `json:"memberCount"`
	AgeDays     int    `json:"ageDays"`
	Stale       bool   `json:"stale"`
}

// GuildExportScan is the result of looking for exports under the WoW folder.
type GuildExportScan struct {
	// Status: ok, no_wow_dir, no_account, no_savedvars, no_export, error.
	Status         string            `json:"status"`
	Message        string            `json:"message,omitempty"`
	Exports        []GuildExportInfo `json:"exports"`
	Warnings       []string          `json:"warnings"`
	StaleAfterDays int               `json:"staleAfterDays"`
}

type scannedGuildExport struct {
	info    GuildExportInfo
	payload guildExportPayload
}

func guildExportID(account, realm, guild string) string {
	sum := sha1.Sum([]byte(strings.ToLower(account) + "\x00" + strings.ToLower(realm) + "\x00" + strings.ToLower(guild)))
	return hex.EncodeToString(sum[:8])
}

// findSavedVariablesFiles lists WTF/Account/<ACCOUNT>/SavedVariables/WowLogsAddon.lua files.
// The addon's TOC declares only account-wide SavedVariables (no per-character file), so that is
// the only place to look.
func findSavedVariablesFiles(wowDir string) (files map[string]string, accountDirFound bool, err error) {
	accountRoot := filepath.Join(wowDir, "WTF", "Account")
	entries, err := os.ReadDir(accountRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	files = map[string]string{}
	for _, entry := range entries {
		if !entry.IsDir() || strings.EqualFold(entry.Name(), "SavedVariables") {
			continue
		}
		path := filepath.Join(accountRoot, entry.Name(), "SavedVariables", savedVariablesFileName)
		if info, statErr := os.Stat(path); statErr == nil && info.Mode().IsRegular() {
			files[entry.Name()] = path
		}
	}
	return files, true, nil
}

func luaString(t *luaTable, key string) (string, bool) {
	s, ok := t.Str[key].(string)
	return s, ok
}

// luaInt reads a whole number; WoW stores numbers as doubles.
func luaInt(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || math.IsInf(f, 0) || math.Abs(f) > 1<<53 {
		return 0, false
	}
	return int64(f), true
}

// payloadFromLua turns one stored export table into the payload, or says why it can't be used.
func payloadFromLua(t *luaTable) (guildExportPayload, error) {
	var p guildExportPayload
	version, ok := luaInt(t.Str["schemaVersion"])
	if !ok {
		return p, fmt.Errorf("it has no schemaVersion")
	}
	if version != guildExportSchema {
		return p, fmt.Errorf("export schema %d is not supported (expected %d); update the uploader and the addon", version, guildExportSchema)
	}
	p.SchemaVersion = guildExportSchema
	if p.GuildName, ok = luaString(t, "guildName"); !ok || strings.TrimSpace(p.GuildName) == "" {
		return p, fmt.Errorf("it has no guild name")
	}
	if p.Realm, ok = luaString(t, "realm"); !ok || strings.TrimSpace(p.Realm) == "" {
		return p, fmt.Errorf("it has no realm")
	}
	if p.ExportedAt, ok = luaInt(t.Str["exportedAt"]); !ok || p.ExportedAt <= 0 {
		return p, fmt.Errorf("it has no export time")
	}

	ranksTable, _ := t.Str["ranks"].(*luaTable)
	ranks := ranksTable.Seq()
	if len(ranks) > guildExportMaxRanks {
		return p, fmt.Errorf("it lists %d ranks", len(ranks))
	}
	p.Ranks = []guildExportRank{}
	for _, raw := range ranks {
		rt, _ := raw.(*luaTable)
		if rt == nil {
			continue
		}
		index, ok := luaInt(rt.Str["rankIndex"])
		if !ok {
			continue
		}
		name, _ := luaString(rt, "name")
		p.Ranks = append(p.Ranks, guildExportRank{RankIndex: int(index), Name: name})
	}

	rosterTable, _ := t.Str["roster"].(*luaTable)
	roster := rosterTable.Seq()
	if len(roster) > guildExportMaxRoster {
		return p, fmt.Errorf("it lists %d members", len(roster))
	}
	p.Roster = make([]guildExportMember, 0, len(roster))
	for _, raw := range roster {
		mt, _ := raw.(*luaTable)
		if mt == nil {
			continue
		}
		name, _ := luaString(mt, "name")
		if strings.TrimSpace(name) == "" {
			continue
		}
		m := guildExportMember{Name: name}
		m.RankName, _ = luaString(mt, "rankName")
		m.Class, _ = luaString(mt, "class")
		m.Zone, _ = luaString(mt, "zone")
		m.PublicNote, _ = luaString(mt, "publicNote")
		m.OfficerNote, _ = luaString(mt, "officerNote")
		if v, ok := luaInt(mt.Str["rankIndex"]); ok {
			m.RankIndex = int(v)
		}
		if v, ok := luaInt(mt.Str["level"]); ok {
			m.Level = int(v)
		}
		m.Online, _ = mt.Str["online"].(bool)
		switch s := mt.Str["status"].(type) {
		case string:
			m.Status = s
		case float64:
			m.Status = fmt.Sprintf("%g", s)
		}
		p.Roster = append(p.Roster, m)
	}
	p.MemberCount = len(p.Roster)
	return p, nil
}

// extractGuildExports finds the exports in one parsed SavedVariables file. When one guild/realm
// appears twice, the newest export wins. Unusable exports become warnings, never errors.
func extractGuildExports(vars map[string]any, account string, now time.Time) ([]scannedGuildExport, []string) {
	db, _ := vars[savedVariablesDBName].(*luaTable)
	if db == nil {
		return nil, nil
	}
	var warnings []string
	var candidates []struct {
		label string
		table *luaTable
	}
	if multi, _ := db.Str["guildExports"].(*luaTable); multi != nil {
		keys := make([]string, 0, len(multi.Str))
		for k := range multi.Str {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if t, _ := multi.Str[k].(*luaTable); t != nil {
				candidates = append(candidates, struct {
					label string
					table *luaTable
				}{k, t})
			}
		}
	}
	if single, _ := db.Str["guildExport"].(*luaTable); single != nil {
		candidates = append(candidates, struct {
			label string
			table *luaTable
		}{"guildExport", single})
	}

	best := map[string]scannedGuildExport{}
	for _, c := range candidates {
		payload, err := payloadFromLua(c.table)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("Account %s: skipped export %q: %v.", account, c.label, err))
			continue
		}
		id := guildExportID(account, payload.Realm, payload.GuildName)
		if prev, ok := best[id]; ok && prev.payload.ExportedAt >= payload.ExportedAt {
			continue
		}
		age := now.Sub(time.Unix(payload.ExportedAt, 0))
		if age < 0 {
			age = 0
		}
		days := int(age.Hours() / 24)
		best[id] = scannedGuildExport{
			payload: payload,
			info: GuildExportInfo{
				ID: id, Account: account, GuildName: payload.GuildName, Realm: payload.Realm,
				ExportedAt: payload.ExportedAt, MemberCount: payload.MemberCount,
				AgeDays: days, Stale: days >= guildExportStaleDays,
			},
		}
	}

	out := make([]scannedGuildExport, 0, len(best))
	for _, e := range best {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].info.ExportedAt != out[j].info.ExportedAt {
			return out[i].info.ExportedAt > out[j].info.ExportedAt
		}
		return out[i].info.ID < out[j].info.ID
	})
	return out, warnings
}

// scanGuildExports reads every account's SavedVariables file under wowDir.
func scanGuildExports(wowDir string, now time.Time) (GuildExportScan, []scannedGuildExport) {
	scan := GuildExportScan{Exports: []GuildExportInfo{}, Warnings: []string{}, StaleAfterDays: guildExportStaleDays}
	if strings.TrimSpace(wowDir) == "" {
		scan.Status = "no_wow_dir"
		scan.Message = "Choose your WoW folder first."
		return scan, nil
	}
	files, accountDir, err := findSavedVariablesFiles(wowDir)
	if err != nil {
		scan.Status, scan.Message = "error", "Could not read the WTF folder: "+err.Error()
		return scan, nil
	}
	if !accountDir {
		scan.Status = "no_account"
		scan.Message = "No WTF\\Account folder in this WoW folder. Log in to the game once, or check the folder."
		return scan, nil
	}
	if len(files) == 0 {
		scan.Status = "no_savedvars"
		scan.Message = "The addon has not saved anything yet. In game, run /wla exportguild, then /reload (or log out)."
		return scan, nil
	}

	accounts := make([]string, 0, len(files))
	for account := range files {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)

	var all []scannedGuildExport
	for _, account := range accounts {
		data, err := readSavedVariables(files[account])
		if err != nil {
			scan.Warnings = append(scan.Warnings, fmt.Sprintf("Account %s: %v.", account, err))
			continue
		}
		vars, err := parseLuaVariables(data)
		if err != nil {
			scan.Warnings = append(scan.Warnings, fmt.Sprintf("Account %s: could not read WowLogsAddon.lua: %v.", account, err))
			continue
		}
		found, warnings := extractGuildExports(vars, account, now)
		all = append(all, found...)
		scan.Warnings = append(scan.Warnings, warnings...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].info.ExportedAt > all[j].info.ExportedAt })
	for _, e := range all {
		scan.Exports = append(scan.Exports, e.info)
	}
	if len(all) == 0 {
		scan.Status = "no_export"
		scan.Message = "No guild export found. In game, open the Guild roster, run /wla exportguild, then /reload (or log out) so WoW saves it."
		return scan, nil
	}
	scan.Status = "ok"
	return scan, all
}

// readSavedVariables reads a file under the size cap (checked before reading, not after).
func readSavedVariables(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > luaMaxFileBytes {
		return nil, fmt.Errorf("WowLogsAddon.lua is %d MiB, over the %d MiB limit", info.Size()>>20, luaMaxFileBytes>>20)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 0, info.Size())
	b := make([]byte, 64<<10)
	for {
		n, rerr := f.Read(b)
		buf = append(buf, b[:n]...)
		if len(buf) > luaMaxFileBytes {
			return nil, fmt.Errorf("WowLogsAddon.lua grew past the %d MiB limit while reading", luaMaxFileBytes>>20)
		}
		if rerr != nil {
			break
		}
	}
	return buf, nil
}

// --- realm matching (mirror of server/services/guildRoster/realmMatch.js) ---

var guildRealmAliases = map[string][]string{
	"Wow_Patagonia":   {"Andes", "Patagonia"},
	"Whitemane_FM_S2": {"FM-S2", "Frostmourne-S2", "Whitemane-FM-S2"},
	"CCWOW_CCWLK":     {"CCWLK", "CCWOW", "CCWOW-CCWLK"},
}

func normalizeRealmToken(v string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(v) {
		switch r {
		case ' ', '\t', '\n', '\r', '_', '-', '\'':
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// realmMatchesServer is a hint for the guild picker only; the server's dry-run decides.
func realmMatchesServer(realm, serverName string) bool {
	r, s := normalizeRealmToken(realm), normalizeRealmToken(serverName)
	if r == "" || s == "" {
		return false
	}
	if r == s || strings.Contains(s, r) {
		return true
	}
	for _, alias := range guildRealmAliases[serverName] {
		if normalizeRealmToken(alias) == r {
			return true
		}
	}
	return false
}
