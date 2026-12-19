package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- helpers ----

type zent struct {
	name string
	data []byte
	mode os.FileMode // 0 = regular
}

func tocText(version string, files ...string) string {
	out := "## Interface: 30300\n## Title: WowLogsAddon\n## Version: " + version + "\n\n"
	for _, f := range files {
		out += f + "\n"
	}
	return out
}

func buildZip(t *testing.T, entries []zent) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func goodEntries(version string, toc ...string) []zent {
	return []zent{
		{name: "WowLogsAddon/", data: nil},
		{name: "WowLogsAddon/WowLogsAddon.toc", data: []byte(tocText(version, toc...))},
		{name: "WowLogsAddon/src/Core.lua", data: []byte("-- core " + version + "\n")},
		{name: "WowLogsAddon/src/RankingsPayload.lua", data: []byte("-- stub payload\n")},
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

type fakeWow struct {
	root, addons, target, configDir, savedVars string
}

const savedVarsContent = "WowLogsAddonDB = { user = 'data' }\n"

func newFakeWow(t *testing.T, installed string) fakeWow {
	t.Helper()
	root := t.TempDir()
	w := fakeWow{
		root:      root,
		addons:    filepath.Join(root, "Interface", "AddOns"),
		configDir: filepath.Join(root, "cfg"),
		savedVars: filepath.Join(root, "WTF", "Account", "X", "SavedVariables", "WowLogsAddon.lua"),
	}
	w.target = filepath.Join(w.addons, "WowLogsAddon")
	if err := os.MkdirAll(w.configDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, w.savedVars, savedVarsContent)
	if installed != "" {
		writeFile(t, filepath.Join(w.target, "WowLogsAddon.toc"), tocText(installed, "src\\Core.lua"))
		writeFile(t, filepath.Join(w.target, "src", "Core.lua"), "-- old core\n")
		writeFile(t, filepath.Join(w.target, "src", "RankingsPayload.lua"), "USER RANKINGS\n")
		writeFile(t, filepath.Join(w.target, "src", rankingsLastCommitJSON), `{"user":true}`)
		writeFile(t, filepath.Join(w.target, "OnlyInOld.lua"), "old only\n")
	} else if err := os.MkdirAll(w.addons, 0755); err != nil {
		t.Fatal(err)
	}
	return w
}

// releaseServer serves a release JSON and its zip. The zip and version can be swapped mid-test.
type releaseServer struct {
	*httptest.Server
	mu       sync.Mutex
	zipBytes []byte
	version  string
	digest   string // override; "auto" computes
	size     int64  // override when non-zero
	dl       int32
}

func newReleaseServer(t *testing.T, version string, zipBytes []byte) *releaseServer {
	t.Helper()
	rs := &releaseServer{zipBytes: zipBytes, version: version, digest: "auto"}
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		sum := sha256.Sum256(rs.zipBytes)
		digest := rs.digest
		if digest == "auto" {
			digest = "sha256:" + hex.EncodeToString(sum[:])
		}
		size := int64(len(rs.zipBytes))
		if rs.size != 0 {
			size = rs.size
		}
		name := "WowLogsAddon-v" + rs.version + ".zip"
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v" + rs.version,
			"assets": []map[string]any{{
				"name": name, "browser_download_url": "http://" + r.Host + "/dl/" + name,
				"size": size, "digest": digest,
			}},
		})
	})
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&rs.dl, 1)
		rs.mu.Lock()
		b := rs.zipBytes
		rs.mu.Unlock()
		_, _ = w.Write(b)
	})
	rs.Server = httptest.NewServer(mux)
	t.Cleanup(rs.Close)
	return rs
}

func (rs *releaseServer) source() addonSource {
	host := strings.TrimPrefix(rs.URL, "http://")
	return addonSource{apiURL: rs.URL + "/api", assetHosts: []string{host}, allowHTTP: true}
}

func (rs *releaseServer) release(t *testing.T) addonRelease {
	t.Helper()
	src := rs.source()
	rel, err := fetchAddonRelease(src.newClient(5*time.Second), src)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func (rs *releaseServer) env(w fakeWow) addonUpdateEnv {
	return addonUpdateEnv{addonsDir: w.addons, configDir: w.configDir, src: rs.source()}
}

// ---- versions ----

func TestAddonVersionCompareAndValidity(t *testing.T) {
	cmp := []struct {
		a, b string
		want int
	}{
		{"1.2.8", "1.2.10", -1}, {"1.2.10", "1.2.8", 1}, {"v1.3.0", "1.3.0", 0},
		{"1.3", "1.3.0", 0}, {"1.3", "1.3.1", -1}, {"2", "1.9.9", 1},
	}
	for _, c := range cmp {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q,%q)=%d want %d", c.a, c.b, got, c.want)
		}
	}
	for _, v := range []string{"1.2.8", "v1.3.0", "1", "1.2.3.4"} {
		if !validAddonVersion(v) {
			t.Errorf("%q should be valid", v)
		}
	}
	for _, v := range []string{"", "latest", "1.2.x", "1..2", "1.2.3.4.5", "v", "1.2-beta", "../1.2"} {
		if validAddonVersion(v) {
			t.Errorf("%q should be invalid", v)
		}
	}
}

// ---- release selection ----

func TestFetchAddonReleaseSelectsAsset(t *testing.T) {
	zb := buildZip(t, goodEntries("1.3.0"))
	rs := newReleaseServer(t, "1.3.0", zb)
	rel := rs.release(t)
	if rel.Version != "1.3.0" || rel.AssetName != "WowLogsAddon-v1.3.0.zip" || rel.AssetSize != int64(len(zb)) {
		t.Fatalf("unexpected release %+v", rel)
	}
	sum := sha256.Sum256(zb)
	if rel.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("digest %q", rel.Digest)
	}
}

func fetchFrom(t *testing.T, handler http.HandlerFunc) (addonRelease, error) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	src := addonSource{apiURL: srv.URL, assetHosts: []string{strings.TrimPrefix(srv.URL, "http://")}, allowHTTP: true}
	return fetchAddonRelease(src.newClient(5*time.Second), src)
}

func jsonHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }
}

func TestFetchAddonReleaseRejections(t *testing.T) {
	host := func(r *http.Request) string { return "http://" + r.Host }
	cases := map[string]http.HandlerFunc{
		"malformed json": jsonHandler("{nope"),
		"draft":          jsonHandler(`{"tag_name":"v1.3.0","draft":true,"assets":[]}`),
		"prerelease":     jsonHandler(`{"tag_name":"v1.3.0","prerelease":true,"assets":[]}`),
		"garbage tag":    jsonHandler(`{"tag_name":"latest","assets":[]}`),
		"wrong host": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"tag_name":"v1.3.0","assets":[{"name":"WowLogsAddon-v1.3.0.zip","browser_download_url":"http://evil.example/WowLogsAddon-v1.3.0.zip","size":100}]}`)
		},
		"oversize": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"tag_name":"v1.3.0","assets":[{"name":"WowLogsAddon-v1.3.0.zip","browser_download_url":"%s/x.zip","size":%d}]}`, host(r), addonMaxZipBytes+1)
		},
		"zero size": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"tag_name":"v1.3.0","assets":[{"name":"WowLogsAddon-v1.3.0.zip","browser_download_url":"%s/x.zip","size":0}]}`, host(r))
		},
		"bad digest format": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"tag_name":"v1.3.0","assets":[{"name":"WowLogsAddon-v1.3.0.zip","browser_download_url":"%s/x.zip","size":100,"digest":"md5:abc"}]}`, host(r))
		},
		"server error": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
	}
	for name, h := range cases {
		if _, err := fetchFrom(t, h); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestFetchAddonReleaseNoAssetKeepsVersion(t *testing.T) {
	rel, err := fetchFrom(t, jsonHandler(`{"tag_name":"v1.3.0","assets":[{"name":"source.zip","browser_download_url":"x","size":1},{"name":"WowLogsAddon.zip","browser_download_url":"x","size":1}]}`))
	if !errors.Is(err, errAddonNoAsset) || rel.Version != "1.3.0" {
		t.Fatalf("got %+v, %v", rel, err)
	}
}

func TestFetchAddonReleaseRateLimit(t *testing.T) {
	for _, code := range []int{403, 429} {
		_, err := fetchFrom(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(code)
		})
		var rl *addonRateLimitError
		if !errors.As(err, &rl) {
			t.Fatalf("%d: want rate limit error, got %v", code, err)
		}
		if d := time.Until(rl.Until); d < 100*time.Second || d > 130*time.Second {
			t.Fatalf("%d: until %v", code, rl.Until)
		}
	}
	h := http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {"2000000000"}}
	if got := addonRetryUntil(h, time.Now()); got.Unix() != 2000000000 {
		t.Fatalf("reset header ignored: %v", got)
	}
}

func TestDefaultSourceAssetURLRules(t *testing.T) {
	src := defaultAddonSource()
	name := "WowLogsAddon-v1.3.0.zip"
	good := "https://github.com/rksdevs/WowLogsAddon/releases/download/v1.3.0/" + name
	if err := src.checkAssetURL(good, "v1.3.0", name); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"http://github.com/rksdevs/WowLogsAddon/releases/download/v1.3.0/" + name,
		"https://evil.example/rksdevs/WowLogsAddon/releases/download/v1.3.0/" + name,
		"https://github.com.evil.example/rksdevs/WowLogsAddon/releases/download/v1.3.0/" + name,
		"https://github.com/someone/else/releases/download/v1.3.0/" + name,
		"https://github.com/rksdevs/WowLogsAddon/releases/download/v1.2.0/" + name,
		"https://user@github.com/rksdevs/WowLogsAddon/releases/download/v1.3.0/" + name,
	} {
		if src.checkAssetURL(bad, "v1.3.0", name) == nil {
			t.Errorf("should refuse %s", bad)
		}
	}
}

func TestAddonSourceFromEnv(t *testing.T) {
	if s, err := addonSourceFromEnv(""); err != nil || s.apiURL != addonReleasesAPI {
		t.Fatalf("default: %+v %v", s, err)
	}
	if s, err := addonSourceFromEnv("http://127.0.0.1:9/api"); err != nil || !s.allowHTTP {
		t.Fatalf("loopback http: %+v %v", s, err)
	}
	if _, err := addonSourceFromEnv("https://example.com/api"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"http://example.com/api", "ftp://127.0.0.1/api", "not a url", "file:///etc/x"} {
		if _, err := addonSourceFromEnv(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestRedirectToOtherHostRefused(t *testing.T) {
	other := httptest.NewServer(jsonHandler("hi"))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	defer srv.Close()
	src := addonSource{assetHosts: []string{strings.TrimPrefix(srv.URL, "http://")}, allowHTTP: true}
	dest := filepath.Join(t.TempDir(), "a.zip")
	if err := downloadAddonZip(src.newClient(5*time.Second), srv.URL+"/a", 0, "", dest); err == nil {
		t.Fatal("redirect to a host outside the allow-list must fail")
	}
	if exists(dest) {
		t.Fatal("no file may remain")
	}
}

func TestDownloadDigestSizeAndCap(t *testing.T) {
	zb := buildZip(t, goodEntries("1.3.0"))
	sum := sha256.Sum256(zb)
	good := "sha256:" + hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(zb) }))
	defer srv.Close()
	src := addonSource{assetHosts: []string{strings.TrimPrefix(srv.URL, "http://")}, allowHTTP: true}
	c := src.newClient(5 * time.Second)
	dir := t.TempDir()

	if err := downloadAddonZip(c, srv.URL, int64(len(zb)), good, filepath.Join(dir, "ok.zip")); err != nil {
		t.Fatal(err)
	}
	if err := downloadAddonZip(c, srv.URL, 0, "", filepath.Join(dir, "nodigest.zip")); err != nil {
		t.Fatalf("no digest allowed when GitHub gives none: %v", err)
	}
	bad := filepath.Join(dir, "bad.zip")
	if err := downloadAddonZip(c, srv.URL, int64(len(zb)), "sha256:"+strings.Repeat("0", 64), bad); err == nil || exists(bad) {
		t.Fatalf("digest mismatch must fail and delete the file: %v", err)
	}
	if err := downloadAddonZip(c, srv.URL, int64(len(zb))+1, "", filepath.Join(dir, "size.zip")); err == nil {
		t.Fatal("size mismatch must fail")
	}
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		chunk := make([]byte, 1<<20)
		for i := 0; i < 10; i++ { // no Content-Length (chunked): the reader limit must stop it
			_, _ = w.Write(chunk)
			w.(http.Flusher).Flush()
		}
	}))
	defer big.Close()
	capped := filepath.Join(dir, "big.zip")
	bsrc := addonSource{assetHosts: []string{strings.TrimPrefix(big.URL, "http://")}, allowHTTP: true}
	if err := downloadAddonZip(bsrc.newClient(10*time.Second), big.URL, 0, "", capped); err == nil || exists(capped) {
		t.Fatalf("oversize download must fail: %v", err)
	}
}

// ---- zip validation ----

func extractTo(t *testing.T, entries []zent, version string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	zp := filepath.Join(dir, "a.zip")
	if err := os.WriteFile(zp, buildZip(t, entries), 0644); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(dir, "stage")
	return stage, extractAddonZip(zp, stage, version)
}

func TestExtractGoodZip(t *testing.T) {
	stage, err := extractTo(t, goodEntries("1.3.0"), "1.3.0")
	if err != nil {
		t.Fatal(err)
	}
	if got := tocVersion(filepath.Join(stage, "WowLogsAddon", "WowLogsAddon.toc")); got != "1.3.0" {
		t.Fatalf("toc version %q", got)
	}
	if !exists(filepath.Join(stage, "WowLogsAddon", "src", "Core.lua")) {
		t.Fatal("Core.lua not extracted")
	}
}

func TestExtractBackslashNamesAreNormalised(t *testing.T) {
	entries := []zent{
		{name: `WowLogsAddon\WowLogsAddon.toc`, data: []byte(tocText("1.3.0"))},
		{name: `WowLogsAddon\src\Core.lua`, data: []byte("x")},
	}
	stage, err := extractTo(t, entries, "1.3.0")
	if err != nil || !exists(filepath.Join(stage, "WowLogsAddon", "src", "Core.lua")) {
		t.Fatalf("backslash zip should extract: %v", err)
	}
}

func TestExtractRejectsBadZips(t *testing.T) {
	good := func() []zent { return goodEntries("1.3.0") }
	with := func(extra ...zent) []zent { return append(good(), extra...) }
	manyEntries := good()
	for i := 0; i < addonMaxEntries; i++ {
		manyEntries = append(manyEntries, zent{name: fmt.Sprintf("WowLogsAddon/src/f%d.lua", i), data: []byte("x")})
	}
	bomb := with(zent{name: "WowLogsAddon/src/zeros.lua", data: make([]byte, addonMaxFileBytes)})
	oversize := with(zent{name: "WowLogsAddon/src/huge.lua", data: make([]byte, addonMaxFileBytes+1)})
	noToc := []zent{{name: "WowLogsAddon/src/Core.lua", data: []byte("x")}}
	noInterface := []zent{{name: "WowLogsAddon/WowLogsAddon.toc", data: []byte("## Version: 1.3.0\n")}}

	cases := map[string][]zent{
		"dotdot":           with(zent{name: "../evil.lua", data: []byte("x")}),
		"nested dotdot":    with(zent{name: "WowLogsAddon/../../x.lua", data: []byte("x")}),
		"backslash dotdot": with(zent{name: `WowLogsAddon\..\..\x.lua`, data: []byte("x")}),
		"absolute":         with(zent{name: "/abs.lua", data: []byte("x")}),
		"drive":            with(zent{name: `C:\x.lua`, data: []byte("x")}),
		"drive slash":      with(zent{name: "C:/x.lua", data: []byte("x")}),
		"nul byte":         with(zent{name: "WowLogsAddon/src/a\x00.lua", data: []byte("x")}),
		"empty segment":    with(zent{name: "WowLogsAddon//a.lua", data: []byte("x")}),
		"stream colon":     with(zent{name: "WowLogsAddon/src/a.lua:evil", data: []byte("x")}),
		"reserved CON":     with(zent{name: "WowLogsAddon/src/CON.lua", data: []byte("x")}),
		"reserved nul":     with(zent{name: "WowLogsAddon/src/nul", data: []byte("x")}),
		"reserved COM1":    with(zent{name: "WowLogsAddon/src/com1.txt", data: []byte("x")}),
		"trailing dot":     with(zent{name: "WowLogsAddon/src/a.lua.", data: []byte("x")}),
		"two top folders":  with(zent{name: "Other/x.lua", data: []byte("x")}),
		"wrong top folder": {{name: "Wrong/WowLogsAddon.toc", data: []byte(tocText("1.3.0"))}},
		"top level file":   with(zent{name: "x.lua", data: []byte("x")}),
		"no toc":           noToc,
		"no interface":     noInterface,
		"toc version diff": goodEntries("1.2.9"),
		"toc version junk": goodEntries("abc"),
		"symlink":          with(zent{name: "WowLogsAddon/src/link.lua", data: []byte("/etc/passwd"), mode: os.ModeSymlink | 0777}),
		"exe":              with(zent{name: "WowLogsAddon/src/x.exe", data: []byte("MZ")}),
		"dll":              with(zent{name: "WowLogsAddon/x.dll", data: []byte("MZ")}),
		"bat":              with(zent{name: "WowLogsAddon/x.bat", data: []byte("x")}),
		"ps1":              with(zent{name: "WowLogsAddon/x.ps1", data: []byte("x")}),
		"lnk":              with(zent{name: "WowLogsAddon/x.lnk", data: []byte("x")}),
		"no extension":     with(zent{name: "WowLogsAddon/src/run", data: []byte("x")}),
		"case duplicate":   with(zent{name: "WowLogsAddon/src/CORE.lua", data: []byte("x")}),
		"exact duplicate":  with(zent{name: "WowLogsAddon/src/Core.lua", data: []byte("y")}),
		"case top folder":  with(zent{name: "wowlogsaddon/src/x.lua", data: []byte("x")}),
		"too many entries": manyEntries,
		"oversize file":    oversize,
		"zip bomb":         bomb,
	}
	for name, entries := range cases {
		stage, err := extractTo(t, entries, "1.3.0")
		if err == nil {
			t.Errorf("%s: expected rejection", name)
			continue
		}
		// Nothing outside the staging root may have been written for traversal cases.
		if strings.Contains(name, "dotdot") {
			if exists(filepath.Join(filepath.Dir(stage), "evil.lua")) || exists(filepath.Join(filepath.Dir(stage), "x.lua")) {
				t.Errorf("%s: wrote outside staging", name)
			}
		}
	}
	if _, err := extractTo(t, nil, "1.3.0"); err == nil {
		t.Error("empty zip must be rejected")
	}
	zp := filepath.Join(t.TempDir(), "junk.zip")
	_ = os.WriteFile(zp, []byte("not a zip"), 0644)
	if err := extractAddonZip(zp, filepath.Join(t.TempDir(), "s"), "1.3.0"); err == nil {
		t.Error("garbage file must be rejected")
	}
}

// ---- install: swap, preserve, rollback ----

func TestUpdateSuccessPreservesRankingsAndWTF(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	zb := buildZip(t, goodEntries("1.3.0", "src\\Core.lua"))
	rs := newReleaseServer(t, "1.3.0", zb)

	res, err := runAddonUpdate(rs.env(w), rs.release(t))
	if err != nil || !res.Installed {
		t.Fatalf("install failed: %+v %v", res, err)
	}
	if got := tocVersion(filepath.Join(w.target, "WowLogsAddon.toc")); got != "1.3.0" {
		t.Fatalf("toc version %q", got)
	}
	if readFile(t, filepath.Join(w.target, "src", "RankingsPayload.lua")) != "USER RANKINGS\n" {
		t.Fatal("user RankingsPayload.lua was not preserved over the zip's stub")
	}
	if readFile(t, filepath.Join(w.target, "src", rankingsLastCommitJSON)) != `{"user":true}` {
		t.Fatal("last-commit sidecar was not preserved")
	}
	if exists(filepath.Join(w.target, "OnlyInOld.lua")) {
		t.Fatal("stale file from the old install must not survive")
	}
	if !strings.Contains(readFile(t, filepath.Join(w.target, "src", "Core.lua")), "1.3.0") {
		t.Fatal("new Core.lua missing")
	}
	if exists(filepath.Join(w.addons, addonOldName)) || exists(filepath.Join(w.addons, addonStagingName)) {
		t.Fatal("extra folders left in AddOns")
	}
	backup := filepath.Join(w.configDir, addonBackupDir, "WowLogsAddon-1.2.8")
	if readFile(t, filepath.Join(backup, "OnlyInOld.lua")) != "old only\n" || res.BackupPath != backup {
		t.Fatalf("backup missing or wrong: %q", res.BackupPath)
	}
	if readFile(t, w.savedVars) != savedVarsContent {
		t.Fatal("WTF SavedVariables were touched")
	}
	if entries, _ := os.ReadDir(filepath.Join(w.configDir, addonUpdateDir)); len(entries) != 0 {
		t.Fatal("downloaded zip not cleaned up")
	}
	if res.RestartNeeded {
		t.Fatal("same TOC file list needs only /reload")
	}
	if msg := addonUpdateMessage(res); msg != "Addon updated to v1.3.0 \u2014 /reload in game" {
		t.Fatalf("message %q", msg)
	}
}

func TestUpdateAddsFilesNeedsRestart(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	entries := append(goodEntries("1.3.0", "src\\Core.lua", "src\\Enrich\\New.lua"),
		zent{name: "WowLogsAddon/src/Enrich/New.lua", data: []byte("-- new")})
	rs := newReleaseServer(t, "1.3.0", buildZip(t, entries))
	res, err := runAddonUpdate(rs.env(w), rs.release(t))
	if err != nil || !res.RestartNeeded {
		t.Fatalf("want restart needed: %+v %v", res, err)
	}
	if !strings.Contains(addonUpdateMessage(res), "restart the game") {
		t.Fatalf("message %q", addonUpdateMessage(res))
	}
}

func TestUpdateOnlyKeepsNewestBackupAndReportsLocalChanges(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
	if _, err := runAddonUpdate(rs.env(w), rs.release(t)); err != nil {
		t.Fatal(err)
	}
	// User edits a shipped file, then 1.4.0 arrives.
	writeFile(t, filepath.Join(w.target, "src", "Core.lua"), "-- user hack\n")
	rs.mu.Lock()
	rs.zipBytes, rs.version = buildZip(t, goodEntries("1.4.0", "src\\Core.lua")), "1.4.0"
	rs.mu.Unlock()
	res, err := runAddonUpdate(rs.env(w), rs.release(t))
	if err != nil || !res.Installed || !res.LocalChanges {
		t.Fatalf("want installed with local changes: %+v %v", res, err)
	}
	if !strings.Contains(addonUpdateNotice(res), "backed up") {
		t.Fatalf("notice %q", addonUpdateNotice(res))
	}
	if readFile(t, filepath.Join(res.BackupPath, "src", "Core.lua")) != "-- user hack\n" {
		t.Fatal("the user's edit must be in the backup")
	}
	entries, _ := os.ReadDir(filepath.Join(w.configDir, addonBackupDir))
	if len(entries) != 1 || entries[0].Name() != "WowLogsAddon-1.3.0" {
		t.Fatalf("only the newest backup should remain: %v", entries)
	}
}

func TestUpdateUnmodifiedHasNoLocalChanges(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
	if _, err := runAddonUpdate(rs.env(w), rs.release(t)); err != nil {
		t.Fatal(err)
	}
	// Rankings sync rewrites preserved files; that is not a local modification.
	writeFile(t, filepath.Join(w.target, "src", "RankingsPayload.lua"), "NEW RANKINGS\n")
	rs.mu.Lock()
	rs.zipBytes, rs.version = buildZip(t, goodEntries("1.4.0", "src\\Core.lua")), "1.4.0"
	rs.mu.Unlock()
	res, err := runAddonUpdate(rs.env(w), rs.release(t))
	if err != nil || !res.Installed || res.LocalChanges {
		t.Fatalf("%+v %v", res, err)
	}
	if readFile(t, filepath.Join(w.target, "src", "RankingsPayload.lua")) != "NEW RANKINGS\n" {
		t.Fatal("payload lost on the second update")
	}
}

// failRename makes renameFn fail when cond matches, restoring it after the test.
func failRename(t *testing.T, cond func(oldp, newp string) bool) {
	t.Helper()
	orig := renameFn
	renameFn = func(o, n string) error {
		if cond(o, n) {
			return errors.New("simulated: Access is denied")
		}
		return orig(o, n)
	}
	t.Cleanup(func() { renameFn = orig })
}

func assertOldIntact(t *testing.T, w fakeWow) {
	t.Helper()
	if tocVersion(filepath.Join(w.target, "WowLogsAddon.toc")) != "1.2.8" {
		t.Fatal("old addon must be back in place")
	}
	if readFile(t, filepath.Join(w.target, "src", "RankingsPayload.lua")) != "USER RANKINGS\n" ||
		readFile(t, filepath.Join(w.target, "OnlyInOld.lua")) != "old only\n" {
		t.Fatal("old addon contents changed")
	}
	if exists(filepath.Join(w.addons, addonOldName)) {
		t.Fatal(".old left behind")
	}
	if readFile(t, w.savedVars) != savedVarsContent {
		t.Fatal("WTF touched")
	}
}

func TestSecondRenameFailureRollsBack(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
	failRename(t, func(o, n string) bool {
		return strings.HasSuffix(n, "WowLogsAddon") && strings.Contains(o, addonStagingName)
	})
	addonWowRunningOrig := addonWowRunning
	addonWowRunning = func() bool { return true }
	t.Cleanup(func() { addonWowRunning = addonWowRunningOrig })

	_, err := runAddonUpdate(rs.env(w), rs.release(t))
	var retry *addonRetryError
	if !errors.As(err, &retry) || !strings.Contains(err.Error(), "close WoW") {
		t.Fatalf("want retryable error with close-WoW hint, got %v", err)
	}
	assertOldIntact(t, w)
	if exists(filepath.Join(w.addons, addonStagingName)) {
		t.Fatal("staging not cleaned up")
	}
}

func TestFirstRenameFailureLeavesTreeConsistent(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
	failRename(t, func(o, n string) bool { return strings.HasSuffix(n, addonOldName) })
	if _, err := runAddonUpdate(rs.env(w), rs.release(t)); err == nil {
		t.Fatal("expected failure")
	}
	assertOldIntact(t, w)
}

func TestRollbackFailureReportsManualRestore(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
	failRename(t, func(o, n string) bool {
		return (strings.HasSuffix(n, "WowLogsAddon") && strings.Contains(o, addonStagingName)) ||
			(strings.HasSuffix(o, addonOldName) && strings.HasSuffix(n, "WowLogsAddon"))
	})
	_, err := runAddonUpdate(rs.env(w), rs.release(t))
	if err == nil || !strings.Contains(err.Error(), "restore it manually from") {
		t.Fatalf("want manual restore message, got %v", err)
	}
	// And the next run recovers the interrupted swap on its own.
	recoverInterruptedSwap(w.addons)
	renameFn = os.Rename
	recoverInterruptedSwap(w.addons)
	assertOldIntact(t, w)
}

func TestPostSwapVerifyFailureRollsBack(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	stage := filepath.Join(t.TempDir(), "stage")
	writeFile(t, filepath.Join(stage, "WowLogsAddon", "WowLogsAddon.toc"), tocText("1.3.0"))
	_, err := installAddon(addonInstallParams{
		addonsDir: w.addons, stagingRoot: stage, backupRoot: filepath.Join(w.configDir, addonBackupDir),
		manifestPath: filepath.Join(w.configDir, addonManifestName), version: "1.4.0", // toc says 1.3.0
	})
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("want rollback, got %v", err)
	}
	assertOldIntact(t, w)
}

func TestInterruptedSwapIsRecovered(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	if err := os.Rename(w.target, filepath.Join(w.addons, addonOldName)); err != nil {
		t.Fatal(err)
	}
	recoverInterruptedSwap(w.addons)
	assertOldIntact(t, w)
}

func TestSkips(t *testing.T) {
	run := func(w fakeWow) error {
		rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
		_, err := runAddonUpdate(rs.env(w), rs.release(t))
		if atomic.LoadInt32(&rs.dl) != 0 {
			t.Fatal("a skipped update must not download")
		}
		return err
	}
	var skip *addonSkipError

	w := newFakeWow(t, "") // absent
	if err := run(w); !errors.As(err, &skip) || exists(w.target) {
		t.Fatalf("absent: %v", err)
	}

	w = newFakeWow(t, "1.2.8")
	if err := os.Mkdir(filepath.Join(w.target, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := run(w); !errors.As(err, &skip) || !strings.Contains(skip.Reason, "git") {
		t.Fatalf("git in target: %v", err)
	}
	assertOldIntact(t, w)

	w = newFakeWow(t, "1.2.8")
	writeFile(t, filepath.Join(w.addons, ".git"), "gitdir: elsewhere") // .git file (worktree style)
	if err := run(w); !errors.As(err, &skip) || !strings.Contains(skip.Reason, "git") {
		t.Fatalf("git in AddOns: %v", err)
	}
	assertOldIntact(t, w)

	w = newFakeWow(t, "") // symlink target
	real := filepath.Join(w.root, "elsewhere", "WowLogsAddon")
	writeFile(t, filepath.Join(real, "WowLogsAddon.toc"), tocText("1.2.8"))
	if err := os.Symlink(real, w.target); err != nil {
		t.Skipf("cannot create symlink here: %v", err)
	}
	if err := run(w); !errors.As(err, &skip) || !strings.Contains(skip.Reason, "link") {
		t.Fatalf("symlink: %v", err)
	}
	if tocVersion(filepath.Join(real, "WowLogsAddon.toc")) != "1.2.8" {
		t.Fatal("link target modified")
	}
}

func TestUpdateIdempotentAndSerialised(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
	rel := rs.release(t)
	env := rs.env(w)

	var wg sync.WaitGroup
	var installed int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := runAddonUpdate(env, rel)
			if err != nil {
				t.Errorf("concurrent update: %v", err)
				return
			}
			if res.Installed {
				atomic.AddInt32(&installed, 1)
			}
		}()
	}
	wg.Wait()
	if installed != 1 || atomic.LoadInt32(&rs.dl) != 1 {
		t.Fatalf("want exactly one install and download, got %d installs, %d downloads", installed, rs.dl)
	}
	res, err := runAddonUpdate(env, rel)
	if err != nil || res.Installed || !res.UpToDate {
		t.Fatalf("second run must be a no-op: %+v %v", res, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(w.configDir, addonBackupDir)); len(entries) != 1 {
		t.Fatalf("backups: %v", entries)
	}
}

func TestNewerInstalledIsNotDowngraded(t *testing.T) {
	w := newFakeWow(t, "1.9.0")
	rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
	res, err := runAddonUpdate(rs.env(w), rs.release(t))
	if err != nil || res.Installed || !res.UpToDate {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestUpdateRefusesBadDigestAndKeepsOldAddon(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	rs := newReleaseServer(t, "1.3.0", buildZip(t, goodEntries("1.3.0", "src\\Core.lua")))
	rs.digest = "sha256:" + strings.Repeat("a", 64)
	if _, err := runAddonUpdate(rs.env(w), rs.release(t)); err == nil {
		t.Fatal("digest mismatch must fail")
	}
	assertOldIntact(t, w)
}

func TestUpdateRefusesMaliciousZipAndKeepsOldAddon(t *testing.T) {
	w := newFakeWow(t, "1.2.8")
	evil := append(goodEntries("1.3.0"), zent{name: "WowLogsAddon/src/x.exe", data: []byte("MZ")})
	rs := newReleaseServer(t, "1.3.0", buildZip(t, evil))
	if _, err := runAddonUpdate(rs.env(w), rs.release(t)); err == nil {
		t.Fatal("must refuse")
	}
	assertOldIntact(t, w)
	if exists(filepath.Join(w.addons, addonStagingName)) {
		t.Fatal("half-extracted staging must be deleted")
	}
}

// ---- setting ----

func TestAddonAutoUpdateDefaultsOnAndRoundTrips(t *testing.T) {
	if !(&App{}).GetAddonAutoUpdate() {
		t.Fatal("a fresh config must default to ON")
	}
	var old Config
	if err := json.Unmarshal([]byte(`{"logDirectory":"C:\\Logs","desktopNotifications":true}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.AddonAutoUpdateOff {
		t.Fatal("an old config without the key must stay ON")
	}

	a := &App{configPath: filepath.Join(t.TempDir(), "config.json")}
	if err := a.SetAddonAutoUpdate(false); err != nil {
		t.Fatal(err)
	}
	if a.GetAddonAutoUpdate() || !strings.Contains(readFile(t, a.configPath), `"addonAutoUpdateOff": true`) {
		t.Fatal("OFF must persist")
	}
	var back Config
	if err := json.Unmarshal([]byte(readFile(t, a.configPath)), &back); err != nil || !back.AddonAutoUpdateOff {
		t.Fatalf("round trip failed: %+v %v", back, err)
	}
	if err := a.SetAddonAutoUpdate(true); err != nil {
		t.Fatal(err)
	}
	if !a.GetAddonAutoUpdate() || strings.Contains(readFile(t, a.configPath), "addonAutoUpdateOff") {
		t.Fatal("ON should drop the key again")
	}
}

func TestMaybeAutoUpdateSkipsWhenOff(t *testing.T) {
	a := &App{configPath: filepath.Join(t.TempDir(), "config.json")}
	a.config.AddonAutoUpdateOff = true
	a.config.WowDirectory = t.TempDir()
	a.maybeAutoUpdateAddon() // must return without touching the network (no panic, no hang)
}

// ---- guard: every file the uploader writes into the addon folder is preserved ----

func TestAddonPreserveListCoversWriters(t *testing.T) {
	consts := map[string]string{"rankingsLastCommitJSON": rankingsLastCommitJSON}
	// Files under src that are deliberately not preserved (none today). Add a reason when adding.
	ignored := map[string]bool{}
	re := regexp.MustCompile(`filepath\.Join\(srcDir,\s*("[^"]+"|[A-Za-z_]\w*)\)`)
	files, _ := filepath.Glob("*.go")
	found := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src := readFile(t, f)
		for _, m := range re.FindAllStringSubmatch(src, -1) {
			arg := strings.TrimSpace(m[1])
			name := strings.Trim(arg, `"`)
			if v, ok := consts[arg]; ok {
				name = v
			}
			found[name] = true
		}
	}
	if len(found) == 0 {
		t.Fatal("guard found no writers; the pattern needs updating")
	}
	for name := range found {
		if !isPreserved("src/"+name) && !ignored[name] {
			t.Errorf("the uploader writes src/%s into the addon folder but it is not in addonPreservedFiles", name)
		}
	}
	if !isPreserved("src/RankingsPayload.lua") || !isPreserved("src/"+rankingsLastCommitJSON) {
		t.Fatal("preserve list lost an entry")
	}
}
