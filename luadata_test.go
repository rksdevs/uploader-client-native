package main

import (
	"strings"
	"testing"
)

func mustParse(t *testing.T, src string) map[string]any {
	t.Helper()
	vars, err := parseLuaVariables([]byte(src))
	if err != nil {
		t.Fatalf("parse failed: %v\n%s", err, src)
	}
	return vars
}

func TestLuaParsesWoWSavedVariablesShape(t *testing.T) {
	src := "\xef\xbb\xbf-- header comment\r\n" +
		"WowLogsAddonDB = {\n" +
		"\t[\"meta\"] = {\n\t\t[\"version\"] = 3,\n\t\t[\"minimap\"] = {\n\t\t\t[\"angle\"] = -12.5,\n\t\t\t[\"hidden\"] = false,\n\t\t},\n\t},\n" +
		"\t[\"names\"] = {\n\t\t\"Alpha\", -- [1]\n\t\t\"Beta\", -- [2]\n\t\t[4] = \"Delta\",\n\t},\n" +
		"\tplain = 'single \\'quoted\\'',\n" +
		"}\n" +
		"Other = true;\n"
	vars := mustParse(t, src)
	db := vars["WowLogsAddonDB"].(*luaTable)
	minimap := db.Str["meta"].(*luaTable).Str["minimap"].(*luaTable)
	if minimap.Str["angle"] != -12.5 || minimap.Str["hidden"] != false {
		t.Fatalf("minimap = %+v", minimap.Str)
	}
	names := db.Str["names"].(*luaTable)
	if seq := names.Seq(); len(seq) != 2 || seq[0] != "Alpha" || seq[1] != "Beta" {
		t.Fatalf("Seq stops at the first gap, got %v", seq)
	}
	if names.Idx[4] != "Delta" {
		t.Fatal("explicit [4] key lost")
	}
	if db.Str["plain"] != "single 'quoted'" {
		t.Fatalf("plain = %q", db.Str["plain"])
	}
	if vars["Other"] != true {
		t.Fatal("second statement lost")
	}
}

func TestLuaStringEscapes(t *testing.T) {
	vars := mustParse(t, `X = "a\"b\\c\nd\9e\065\x41\z
	   f\|g"`)
	if got, want := vars["X"], "a\"b\\c\nd\teAAf|g"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestLuaNumbers(t *testing.T) {
	vars := mustParse(t, `T = { 1, -2, 3.5, 1e3, 2E-2, 0x1F, -0x10, 1e999 }`)
	seq := vars["T"].(*luaTable).Seq()
	want := []float64{1, -2, 3.5, 1000, 0.02, 31, -16}
	for i, w := range want {
		if seq[i] != w {
			t.Fatalf("seq[%d]=%v want %v", i, seq[i], w)
		}
	}
	if len(seq) != 8 {
		t.Fatalf("len=%d", len(seq))
	}
}

func TestLuaNilAndEmpty(t *testing.T) {
	vars := mustParse(t, `T = { a = nil, nil, "x", {} }; E = {}`)
	tbl := vars["T"].(*luaTable)
	if _, ok := tbl.Str["a"]; ok {
		t.Fatal("nil value kept")
	}
	if tbl.Idx[2] != "x" || tbl.Idx[3] == nil {
		t.Fatalf("positions after nil must count: %+v", tbl.Idx)
	}
	if len(vars["E"].(*luaTable).Seq()) != 0 {
		t.Fatal("empty table should be empty")
	}
}

func TestLuaBlockCommentsAreSkipped(t *testing.T) {
	vars := mustParse(t, "--[[ a = loadstring('x') ]] A = 1 --[==[ ]] still comment ]==] B = 2")
	if vars["A"] != 1.0 || vars["B"] != 2.0 {
		t.Fatalf("vars=%v", vars)
	}
}

func TestLuaRejectsAnythingExecutable(t *testing.T) {
	bad := map[string]string{
		"function call":        `X = loadstring("os.exit()")()`,
		"call as value":        `X = {1, f(2)}`,
		"identifier value":     `X = foo`,
		"method call":          `X = {a = os.time()}`,
		"concat":               `X = "a" .. "b"`,
		"arithmetic":           `X = 1 + 2`,
		"local":                `local X = 1`,
		"statement call":       `X = 1 print("hi")`,
		"function keyword":     `X = function() end`,
		"long string":          `X = [[hello]]`,
		"long string level":    `X = [==[hello]==]`,
		"long string in table": `X = { [[hi]] }`,
		"comparison":           `X == 1`,
		"unterminated string":  `X = "abc`,
		"newline in string":    "X = \"ab\ncd\"",
		"unterminated table":   `X = { 1, 2`,
		"unterminated comment": `--[[ never closed`,
		"bad escape":           `X = "\q"`,
		"decimal escape":       `X = "\300"`,
		"table key table":      `X = { [{}] = 1 }`,
		"table key bool":       `X = { [true] = 1 }`,
		"fractional key":       `X = { [1.5] = 1 }`,
		"missing separator":    `X = { 1 2 }`,
		"bad number":           `X = 12abc`,
		"double dot number":    `X = 1..2`,
		"empty hex":            `X = 0x`,
		"no assignment":        `X`,
		"semicolon alone":      `= 1`,
	}
	for name, src := range bad {
		if _, err := parseLuaVariables([]byte(src)); err == nil {
			t.Errorf("%s: %q should be rejected", name, src)
		}
	}
}

func TestLuaDepthCap(t *testing.T) {
	ok := "X = " + strings.Repeat("{", luaMaxDepth) + strings.Repeat("}", luaMaxDepth)
	if _, err := parseLuaVariables([]byte(ok)); err != nil {
		t.Fatalf("depth %d should parse: %v", luaMaxDepth, err)
	}
	deep := "X = " + strings.Repeat("{", luaMaxDepth+1) + strings.Repeat("}", luaMaxDepth+1)
	if _, err := parseLuaVariables([]byte(deep)); err == nil {
		t.Fatal("too-deep nesting should be rejected")
	}
	// A hostile file must fail fast rather than recurse into the stack.
	huge := "X = " + strings.Repeat("{", 5_000_000)
	if _, err := parseLuaVariables([]byte(huge)); err == nil {
		t.Fatal("pathological nesting should be rejected")
	}
}

func TestLuaFileSizeCap(t *testing.T) {
	big := make([]byte, luaMaxFileBytes+1)
	if _, err := parseLuaVariables(big); err == nil {
		t.Fatal("oversize file should be rejected")
	}
}

func TestLuaStringLengthCap(t *testing.T) {
	src := `X = "` + strings.Repeat("a", luaMaxStringBytes+10) + `"`
	if _, err := parseLuaVariables([]byte(src)); err == nil {
		t.Fatal("a single enormous string should be rejected")
	}
}

func TestLuaValueCountCap(t *testing.T) {
	// luaMaxValues entries of `0,` is ~4 MB, well under the file cap.
	src := "X = {" + strings.Repeat("0,", luaMaxValues+10) + "}"
	if _, err := parseLuaVariables([]byte(src)); err == nil {
		t.Fatal("too many values should be rejected")
	}
}

func TestLuaErrorsCarryALineNumber(t *testing.T) {
	_, err := parseLuaVariables([]byte("A = 1\nB = 2\nC = oops\n"))
	if err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("err = %v", err)
	}
}
