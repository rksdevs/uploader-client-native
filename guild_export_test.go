package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

// exportLua renders one export the way WoW writes a SavedVariables table.
func exportLua(guild, realm string, exportedAt int64, members ...string) string {
	var roster strings.Builder
	for i, m := range members {
		fmt.Fprintf(&roster, `{ ["name"] = %q, ["rankName"] = "Raider", ["rankIndex"] = %d, ["level"] = 80, ["class"] = "Mage", ["zone"] = "Dalaran", ["publicNote"] = "", ["officerNote"] = "n", ["online"] = false, ["status"] = "" }, -- [%d]`+"\n", m, i%3, i+1)
	}
	return fmt.Sprintf(`{
	["schemaVersion"] = 1,
	["exportedAt"] = %d,
	["guildName"] = %q,
	["realm"] = %q,
	["memberCount"] = %d,
	["ranks"] = {
		{ ["rankIndex"] = 0, ["name"] = "Guild Master" }, -- [1]
		{ ["rankIndex"] = 1, ["name"] = "Raider" }, -- [2]
	},
	["roster"] = {
		%s
	},
}`, exportedAt, guild, realm, len(members), roster.String())
}

func savedVars(body string) string {
	return "WowLogsAddonDB = {\n[\"meta\"] = { [\"version\"] = 1 },\n" + body + "\n}\n"
}

func writeSV(t *testing.T, wow, account, content string) {
	t.Helper()
	dir := filepath.Join(wow, "WTF", "Account", account, "SavedVariables")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, savedVariablesFileName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanFindsExportsAcrossAccounts(t *testing.T) {
	wow := t.TempDir()
	recent := testNow.Add(-48 * time.Hour).Unix()
	old := testNow.Add(-30 * 24 * time.Hour).Unix()
	writeSV(t, wow, "ACC1", savedVars(`["guildExports"] = {
		["Onyxia|Alpha"] = `+exportLua("Alpha", "Onyxia", recent, "Aa", "Bb")+`,
		["Lordaeron|Beta"] = `+exportLua("Beta", "Lordaeron", old, "Cc")+`,
	},`))
	writeSV(t, wow, "ACC2", savedVars(`["guildExport"] = `+exportLua("Gamma", "Icecrown", recent+60, "Dd")+`,`))
	// The shared "SavedVariables" folder directly under Account is not an account.
	if err := os.MkdirAll(filepath.Join(wow, "WTF", "Account", "SavedVariables"), 0o755); err != nil {
		t.Fatal(err)
	}

	scan, full := scanGuildExports(wow, testNow)
	if scan.Status != "ok" || len(scan.Exports) != 3 || len(full) != 3 {
		t.Fatalf("scan = %+v", scan)
	}
	if scan.Exports[0].GuildName != "Gamma" || scan.Exports[0].Account != "ACC2" {
		t.Fatalf("newest first expected: %+v", scan.Exports)
	}
	byGuild := map[string]GuildExportInfo{}
	for _, e := range scan.Exports {
		byGuild[e.GuildName] = e
	}
	if a := byGuild["Alpha"]; a.MemberCount != 2 || a.AgeDays != 2 || a.Stale || a.Realm != "Onyxia" {
		t.Fatalf("Alpha = %+v", a)
	}
	if b := byGuild["Beta"]; !b.Stale || b.AgeDays != 30 {
		t.Fatalf("Beta should be stale: %+v", b)
	}
}

func TestScanNewestOfDuplicateGuildWins(t *testing.T) {
	wow := t.TempDir()
	older := testNow.Add(-72 * time.Hour).Unix()
	newer := testNow.Add(-1 * time.Hour).Unix()
	writeSV(t, wow, "ACC", savedVars(`["guildExports"] = {
		["a"] = `+exportLua("Alpha", "Onyxia", older, "Old1")+`,
		["b"] = `+exportLua("alpha", "onyxia", newer, "New1", "New2")+`,
	},`))
	_, full := scanGuildExports(wow, testNow)
	if len(full) != 1 || full[0].info.MemberCount != 2 || full[0].payload.Roster[0].Name != "New1" {
		t.Fatalf("expected the newer export, got %+v", full)
	}
}

func TestScanStates(t *testing.T) {
	if scan, _ := scanGuildExports("  ", testNow); scan.Status != "no_wow_dir" {
		t.Fatalf("status = %s", scan.Status)
	}
	wow := t.TempDir()
	if scan, _ := scanGuildExports(wow, testNow); scan.Status != "no_account" {
		t.Fatalf("status = %s", scan.Status)
	}
	if err := os.MkdirAll(filepath.Join(wow, "WTF", "Account", "ACC", "SavedVariables"), 0o755); err != nil {
		t.Fatal(err)
	}
	if scan, _ := scanGuildExports(wow, testNow); scan.Status != "no_savedvars" {
		t.Fatalf("status = %s", scan.Status)
	}
	writeSV(t, wow, "ACC", savedVars(`["rankings"] = {},`))
	if scan, _ := scanGuildExports(wow, testNow); scan.Status != "no_export" || len(scan.Exports) != 0 {
		t.Fatalf("scan = %+v", scan)
	}
}

func TestScanSkipsBadExportsWithWarnings(t *testing.T) {
	wow := t.TempDir()
	good := exportLua("Good", "Onyxia", testNow.Unix()-10, "Aa")
	v2 := strings.Replace(exportLua("Future", "Onyxia", testNow.Unix()-10, "Aa"), `["schemaVersion"] = 1`, `["schemaVersion"] = 2`, 1)
	noGuild := strings.Replace(exportLua("X", "Onyxia", testNow.Unix()-10, "Aa"), `["guildName"] = "X",`, "", 1)
	noTime := strings.Replace(exportLua("NoTime", "Onyxia", 5, "Aa"), `["exportedAt"] = 5,`, "", 1)
	writeSV(t, wow, "ACC", savedVars(`["guildExports"] = {
		["good"] = `+good+`, ["v2"] = `+v2+`, ["noguild"] = `+noGuild+`, ["notime"] = `+noTime+`, ["junk"] = "text",
	},`))
	scan, _ := scanGuildExports(wow, testNow)
	if scan.Status != "ok" || len(scan.Exports) != 1 || scan.Exports[0].GuildName != "Good" {
		t.Fatalf("scan = %+v", scan)
	}
	if len(scan.Warnings) != 3 {
		t.Fatalf("want 3 warnings, got %v", scan.Warnings)
	}
	joined := strings.Join(scan.Warnings, "\n")
	for _, want := range []string{"schema 2", "no guild name", "no export time"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q:\n%s", want, joined)
		}
	}
}

func TestScanReportsUnparsableAndMaliciousFiles(t *testing.T) {
	wow := t.TempDir()
	writeSV(t, wow, "BAD", `WowLogsAddonDB = loadstring("os.execute('calc')")()`)
	writeSV(t, wow, "OK", savedVars(`["guildExport"] = `+exportLua("Good", "Onyxia", testNow.Unix()-10, "Aa")+`,`))
	scan, _ := scanGuildExports(wow, testNow)
	if scan.Status != "ok" || len(scan.Exports) != 1 {
		t.Fatalf("one bad account must not hide the good one: %+v", scan)
	}
	if len(scan.Warnings) != 1 || !strings.Contains(scan.Warnings[0], "Account BAD") {
		t.Fatalf("warnings = %v", scan.Warnings)
	}
}

func TestScanRefusesHugeFileWithoutReadingIt(t *testing.T) {
	wow := t.TempDir()
	dir := filepath.Join(wow, "WTF", "Account", "BIG", "SavedVariables")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, savedVariablesFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(luaMaxFileBytes + 1); err != nil { // sparse; nothing is written
		t.Fatal(err)
	}
	f.Close()
	scan, _ := scanGuildExports(wow, testNow)
	if scan.Status != "no_export" || len(scan.Warnings) != 1 || !strings.Contains(scan.Warnings[0], "limit") {
		t.Fatalf("scan = %+v", scan)
	}
}

func TestPayloadFieldsAndDefaults(t *testing.T) {
	wow := t.TempDir()
	// A member with missing optional keys, one without a name, and a numeric status.
	body := `["guildExport"] = {
		["schemaVersion"] = 1, ["exportedAt"] = 1760000000, ["guildName"] = "G", ["realm"] = "Onyxia",
		["ranks"] = { { ["rankIndex"] = 0, ["name"] = "GM" } },
		["roster"] = {
			{ ["name"] = "Solo", ["rankIndex"] = 0, ["status"] = 1 },
			{ ["rankName"] = "nameless" },
			{ ["name"] = "Zed", ["level"] = 70.0, ["online"] = true },
		},
	},`
	writeSV(t, wow, "ACC", savedVars(body))
	_, full := scanGuildExports(wow, testNow)
	if len(full) != 1 {
		t.Fatal("export not found")
	}
	p := full[0].payload
	if p.MemberCount != 2 || len(p.Roster) != 2 || p.Roster[0].Status != "1" || p.Roster[1].Level != 70 || !p.Roster[1].Online {
		t.Fatalf("payload = %+v", p)
	}
	if p.SchemaVersion != 1 || p.ExportedAt != 1760000000 || len(p.Ranks) != 1 {
		t.Fatalf("payload = %+v", p)
	}
}

func TestRealmMatchMirrorsServer(t *testing.T) {
	cases := []struct {
		realm, server string
		want          bool
	}{
		{"Onyxia", "Warmane_Onyxia", true},
		{"Warmane-Onyxia", "Warmane_Onyxia", true},
		{"Icecrown", "Warmane_Onyxia", false},
		{"Andes", "Wow_Patagonia", true},
		{"FM-S2", "Whitemane_FM_S2", true},
		{"CCWLK", "CCWOW_CCWLK", true},
		{"", "Warmane_Onyxia", false},
		{"Onyxia", "", false},
	}
	for _, c := range cases {
		if got := realmMatchesServer(c.realm, c.server); got != c.want {
			t.Errorf("%q vs %q: got %v", c.realm, c.server, got)
		}
	}
}

func TestGuildOptionsOrdersRealmMatchesFirst(t *testing.T) {
	opts := guildOptions([]siteGuild{
		{ID: 1, Name: "Zeta", ServerName: "Warmane_Icecrown"},
		{ID: 2, Name: "Beta", ServerName: "Warmane_Onyxia"},
		{ID: 3, Name: "Alpha", ServerName: "Warmane_Onyxia"},
		{ID: 4, Name: "Mine", ServerName: "Warmane_Onyxia"},
	}, "Onyxia", "mine")
	var ids []int
	for _, o := range opts {
		ids = append(ids, o.ID)
	}
	if fmt.Sprint(ids) != "[4 3 2 1]" || !opts[0].NameMatch || opts[3].RealmMatch {
		t.Fatalf("order = %v opts=%+v", ids, opts)
	}
}
