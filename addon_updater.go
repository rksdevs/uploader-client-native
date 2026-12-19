package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// Keep-the-addon-up-to-date (WP-U4). The updater only installs a built release asset
// (WowLogsAddon-vX.Y.Z.zip, see the addon repo's release workflow), never GitHub's auto zipball.
// It trusts the GitHub account that owns rksdevs/WowLogsAddon: it installs Lua that WoW will run.
// Mitigations: https origin allow-list, pinned repo path, extension allow-list, size and zip-bomb
// limits, and the asset digest when GitHub supplies one.

const (
	addonFolderName   = "WowLogsAddon"
	addonTocName      = "WowLogsAddon.toc"
	addonReleaseEnv   = "WOWLOGS_ADDON_RELEASE_API"
	addonRepoPath     = "/rksdevs/WowLogsAddon/releases/download/"
	addonMaxZipBytes  = 8 << 20
	addonMaxEntries   = 2000
	addonMaxTotal     = 20 << 20
	addonMaxFileBytes = 4 << 20
	// Total uncompressed over compressed above this is a zip bomb. Only applied once the archive
	// expands past addonRatioFloor, because a handful of tiny files can compress oddly well.
	addonMaxRatio     = 200
	addonRatioFloor   = 64 << 10
	addonStagingName  = ".WowLogsAddon.staging"
	addonOldName      = ".WowLogsAddon.old"
	addonManifestName = "addon-install.json"
	addonUpdateDir    = "addon-update"
	addonBackupDir    = "addon-backups"
)

// addonPreservedFiles are written into the addon folder by the uploader itself (rankings sent to
// the addon), so a folder swap must carry them over from the old folder and let them win over the
// release zip's copy (the repo ships a stub RankingsPayload.lua). Writers: app.go
// commitAddonRankingsResponseBody and the raid/party and guild commits. TestAddonPreserveListCoversWriters
// greps the Go source for `filepath.Join(srcDir, ...)` writers so this list cannot drift silently.
var addonPreservedFiles = []string{
	"src/RankingsPayload.lua",
	"src/" + rankingsLastCommitJSON,
}

var addonNameRe = regexp.MustCompile(`^WowLogsAddon-v?[0-9.]+\.zip$`)
var addonVersionRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}$`)
var addonDigestRe = regexp.MustCompile(`^sha256:[0-9a-fA-F]{64}$`)

var addonAllowedExt = map[string]bool{
	".lua": true, ".toc": true, ".xml": true, ".tga": true, ".blp": true,
	".ttf": true, ".txt": true, ".md": true, ".json": true,
}

// renameFn is os.Rename; tests replace it to force swap failures.
var renameFn = os.Rename

// addonWowRunning is replaced in tests.
var addonWowRunning = isWowProcessRunning

// validAddonVersion accepts dotted numeric versions only: compareVersions treats garbage as 0, so
// a garbage "latest" would otherwise look older or equal.
func validAddonVersion(v string) bool {
	return addonVersionRe.MatchString(strings.TrimPrefix(strings.TrimSpace(v), "v"))
}

// ---- Release lookup ----

type addonRelease struct {
	Version    string
	AssetName  string
	AssetURL   string
	AssetSize  int64
	Digest     string // "sha256:<hex>" or empty
	Prerelease bool
}

var errAddonNoAsset = errors.New("the latest release has no installable addon zip")

type addonRateLimitError struct{ Until time.Time }

func (e *addonRateLimitError) Error() string {
	return fmt.Sprintf("GitHub rate limit reached; next check after %s", e.Until.Format("15:04"))
}

// addonSource says where releases come from and which hosts an asset may be fetched from.
type addonSource struct {
	apiURL         string
	assetHosts     []string // hosts (host or host:port) the asset URL itself may use
	redirectHosts  []string // extra hosts a redirect may land on
	allowHTTP      bool     // test/dev override on loopback only
	repoPathPrefix string   // "" skips the path check (override source)
}

func defaultAddonSource() addonSource {
	return addonSource{
		apiURL:         addonReleasesAPI,
		assetHosts:     []string{"github.com"},
		redirectHosts:  []string{"api.github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"},
		repoPathPrefix: addonRepoPath,
	}
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(host)
	return h == "localhost" || h == "127.0.0.1" || h == "::1" || h == "[::1]"
}

// addonSourceFromEnv returns the default source, or the WOWLOGS_ADDON_RELEASE_API override
// (loopback or https only) for testing. With an override the asset must be on the override's host.
func addonSourceFromEnv(override string) (addonSource, error) {
	override = strings.TrimSpace(override)
	if override == "" {
		return defaultAddonSource(), nil
	}
	u, err := url.Parse(override)
	if err != nil || u.Host == "" {
		return addonSource{}, fmt.Errorf("%s is not a valid URL", addonReleaseEnv)
	}
	loopback := isLoopbackHost(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return addonSource{}, fmt.Errorf("%s must be https or loopback http", addonReleaseEnv)
	}
	return addonSource{apiURL: override, assetHosts: []string{u.Host}, allowHTTP: u.Scheme == "http"}, nil
}

func hostIn(list []string, host string) bool {
	for _, h := range list {
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

// checkURL enforces scheme and host for an asset URL.
func (s addonSource) checkAssetURL(raw, tag, name string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("asset link is not a URL")
	}
	if u.Scheme != "https" && !(s.allowHTTP && u.Scheme == "http") {
		return fmt.Errorf("asset link is not https")
	}
	if u.User != nil || !hostIn(s.assetHosts, u.Host) {
		return fmt.Errorf("asset link points outside the release host")
	}
	if s.repoPathPrefix != "" {
		want := s.repoPathPrefix + tag + "/" + name
		if u.Path != want {
			return fmt.Errorf("asset link is not this repository's release download")
		}
	}
	return nil
}

func (s addonSource) newClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "https" && !(s.allowHTTP && req.URL.Scheme == "http") {
				return fmt.Errorf("redirect to a non-https address refused")
			}
			if !hostIn(s.redirectHosts, req.URL.Host) && !hostIn(s.assetHosts, req.URL.Host) {
				return fmt.Errorf("redirect to %s refused", req.URL.Host)
			}
			return nil
		},
	}
}

func addonRetryUntil(h http.Header, now time.Time) time.Time {
	if v := h.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
			return now.Add(time.Duration(secs) * time.Second)
		}
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return time.Unix(reset, 0)
		}
	}
	return now.Add(time.Hour)
}

// fetchAddonRelease reads the latest release. When the release is newer-looking but has no usable
// asset it still returns the Version together with errAddonNoAsset so the UI can show "latest".
func fetchAddonRelease(client *http.Client, src addonSource) (addonRelease, error) {
	var rel addonRelease
	req, err := http.NewRequest(http.MethodGet, src.apiURL, nil)
	if err != nil {
		return rel, err
	}
	req.Header.Set("User-Agent", "WoWLogsUploader")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return rel, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return rel, &addonRateLimitError{Until: addonRetryUntil(resp.Header, time.Now())}
	}
	if resp.StatusCode != http.StatusOK {
		return rel, fmt.Errorf("release check failed: %s", resp.Status)
	}
	var parsed struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Size   int64  `json:"size"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return rel, fmt.Errorf("could not read the release: %w", err)
	}
	if parsed.Draft || parsed.Prerelease {
		return rel, fmt.Errorf("the latest release is a draft or prerelease")
	}
	version := strings.TrimPrefix(strings.TrimSpace(parsed.TagName), "v")
	if !validAddonVersion(version) {
		return rel, fmt.Errorf("the latest release tag %q is not a version", parsed.TagName)
	}
	rel.Version = version
	for _, asset := range parsed.Assets {
		if !addonNameRe.MatchString(asset.Name) {
			continue
		}
		if err := src.checkAssetURL(asset.URL, parsed.TagName, asset.Name); err != nil {
			return rel, fmt.Errorf("release asset refused: %w", err)
		}
		if asset.Size <= 0 || asset.Size > addonMaxZipBytes {
			return rel, fmt.Errorf("release asset refused: size %d is outside the allowed range", asset.Size)
		}
		if asset.Digest != "" && !addonDigestRe.MatchString(asset.Digest) {
			return rel, fmt.Errorf("release asset refused: unsupported digest format")
		}
		rel.AssetName, rel.AssetURL, rel.AssetSize, rel.Digest = asset.Name, asset.URL, asset.Size, strings.ToLower(asset.Digest)
		return rel, nil
	}
	return rel, errAddonNoAsset
}

var addonRel struct {
	mu    sync.Mutex
	rel   addonRelease
	at    time.Time
	until time.Time // rate-limit back-off
	err   error
}

// cachedAddonRelease keeps the hour cache the old latestAddonVersion had. A failed check keeps the
// previous value and is not retried before the next window (no retry storm). force bypasses the
// hour cache (manual update) but never a rate-limit back-off.
func cachedAddonRelease(force bool) (addonRelease, error) {
	addonRel.mu.Lock()
	defer addonRel.mu.Unlock()
	now := time.Now()
	if now.Before(addonRel.until) {
		return addonRel.rel, addonRel.err
	}
	if !force && !addonRel.at.IsZero() && now.Sub(addonRel.at) < time.Hour {
		return addonRel.rel, addonRel.err
	}
	addonRel.at = now
	src, err := addonSourceFromEnv(os.Getenv(addonReleaseEnv))
	if err != nil {
		addonRel.err = err
		return addonRel.rel, err
	}
	rel, err := fetchAddonRelease(src.newClient(10*time.Second), src)
	var rl *addonRateLimitError
	switch {
	case errors.As(err, &rl):
		addonRel.until = rl.Until
		log.Printf("[Addon] %v\n", err)
	case err != nil && !errors.Is(err, errAddonNoAsset):
		log.Printf("[Addon] Latest version check failed: %v\n", err)
	}
	if rel.Version != "" {
		addonRel.rel = rel
	}
	addonRel.err = err
	return addonRel.rel, err
}

func latestAddonVersion() string {
	rel, _ := cachedAddonRelease(false)
	return rel.Version
}

// ---- Download ----

func downloadAddonZip(client *http.Client, rawURL string, wantSize int64, wantDigest, dest string) (err error) {
	resp, err := client.Get(rawURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: %s", resp.Status)
	}
	if resp.ContentLength > addonMaxZipBytes {
		return fmt.Errorf("the addon download is too large")
	}
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(dest)
		}
	}()
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, hash), io.LimitReader(resp.Body, addonMaxZipBytes+1))
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return copyErr
	}
	if n > addonMaxZipBytes {
		return fmt.Errorf("the addon download is too large")
	}
	if wantSize > 0 && n != wantSize {
		return fmt.Errorf("the addon download has the wrong size")
	}
	if wantDigest != "" {
		if got := "sha256:" + hex.EncodeToString(hash.Sum(nil)); !strings.EqualFold(got, wantDigest) {
			return fmt.Errorf("the addon download failed its checksum")
		}
	} else {
		log.Println("[Addon] Release has no digest; relying on https origin and size limits")
	}
	return nil
}

// ---- Zip validation and extraction ----

var addonReservedNames = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}

func isReservedWindowsName(seg string) bool {
	base := strings.ToUpper(seg)
	if i := strings.Index(base, "."); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimRight(base, " ")
	if addonReservedNames[base] {
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9' {
		return true
	}
	return false
}

// zipEntryPath normalises and validates one entry name into clean segments.
func zipEntryPath(name string) (segs []string, isDir bool, err error) {
	if strings.ContainsRune(name, 0) {
		return nil, false, fmt.Errorf("entry name contains NUL")
	}
	name = strings.ReplaceAll(name, `\`, "/")
	if strings.HasPrefix(name, "/") {
		return nil, false, fmt.Errorf("absolute path %q", name)
	}
	if len(name) >= 2 && name[1] == ':' {
		return nil, false, fmt.Errorf("drive path %q", name)
	}
	isDir = strings.HasSuffix(name, "/")
	segs = strings.Split(strings.TrimSuffix(name, "/"), "/")
	for _, seg := range segs {
		switch {
		case seg == "" || seg == "." || seg == "..":
			return nil, false, fmt.Errorf("unsafe path %q", name)
		case strings.ContainsAny(seg, `:<>"|?*`) || strings.IndexFunc(seg, func(r rune) bool { return r < 32 }) >= 0:
			return nil, false, fmt.Errorf("unsafe characters in %q", name)
		case strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " "):
			return nil, false, fmt.Errorf("unsafe name %q", name)
		case isReservedWindowsName(seg):
			return nil, false, fmt.Errorf("reserved name in %q", name)
		}
	}
	return segs, isDir, nil
}

// extractAddonZip validates zipPath and writes it under stagingRoot/WowLogsAddon. It checks the
// shipped .toc against wantVersion. On any error the caller deletes stagingRoot.
func extractAddonZip(zipPath, stagingRoot, wantVersion string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("the addon download is not a valid zip: %w", err)
	}
	defer zr.Close()
	if len(zr.File) == 0 || len(zr.File) > addonMaxEntries {
		return fmt.Errorf("the addon zip has an unexpected number of entries (%d)", len(zr.File))
	}
	var declared, compressed uint64
	for _, f := range zr.File {
		declared += f.UncompressedSize64
		compressed += f.CompressedSize64
	}
	if declared > addonMaxTotal {
		return fmt.Errorf("the addon zip expands to too much data")
	}
	if declared > addonRatioFloor && declared/(compressed+1) > addonMaxRatio {
		return fmt.Errorf("the addon zip compression ratio is suspicious")
	}
	// Validate every entry before writing anything.
	seen := map[string]bool{}
	type planned struct {
		f   *zip.File
		rel []string // segments below the top folder
		dir bool
	}
	var plan []planned
	for _, f := range zr.File {
		segs, isDir, err := zipEntryPath(f.Name)
		if err != nil {
			return err
		}
		if segs[0] != addonFolderName {
			return fmt.Errorf("the addon zip must contain only the %s folder (found %q)", addonFolderName, f.Name)
		}
		if mode := f.Mode(); mode&(os.ModeSymlink|os.ModeDevice|os.ModeNamedPipe|os.ModeSocket|os.ModeCharDevice|os.ModeIrregular) != 0 {
			return fmt.Errorf("the addon zip contains a link or special file %q", f.Name)
		}
		key := strings.ToLower(strings.Join(segs, "/"))
		if seen[key] {
			return fmt.Errorf("the addon zip has duplicate entries for %q", f.Name)
		}
		seen[key] = true
		if !isDir {
			if len(segs) < 2 {
				return fmt.Errorf("unexpected file %q at the top of the zip", f.Name)
			}
			if !addonAllowedExt[strings.ToLower(path.Ext(segs[len(segs)-1]))] {
				return fmt.Errorf("the addon zip contains a disallowed file type: %q", f.Name)
			}
			if f.UncompressedSize64 > addonMaxFileBytes {
				return fmt.Errorf("the addon zip contains an oversized file %q", f.Name)
			}
		}
		plan = append(plan, planned{f: f, rel: segs, dir: isDir})
	}
	if err := os.MkdirAll(stagingRoot, 0755); err != nil {
		return err
	}
	var written int64
	for _, p := range plan {
		dest := filepath.Join(append([]string{stagingRoot}, p.rel...)...)
		if rel, err := filepath.Rel(stagingRoot, dest); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("entry %q escapes the staging folder", p.f.Name)
		}
		if p.dir {
			if err := os.MkdirAll(dest, 0755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		n, err := writeZipEntry(p.f, dest, addonMaxTotal-written)
		written += n
		if err != nil {
			return err
		}
	}
	toc := filepath.Join(stagingRoot, addonFolderName, addonTocName)
	data, err := os.ReadFile(toc)
	if err != nil {
		return fmt.Errorf("the addon zip has no %s", addonTocName)
	}
	if !tocHasInterface(string(data)) {
		return fmt.Errorf("the addon zip is not for WotLK 3.3.5a (## Interface: 30300)")
	}
	got := tocVersion(toc)
	if !validAddonVersion(got) || compareVersions(got, wantVersion) != 0 {
		return fmt.Errorf("the addon zip is version %q, expected %s", got, wantVersion)
	}
	return nil
}

func tocHasInterface(toc string) bool {
	for _, line := range strings.Split(toc, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "## Interface:"); ok {
			return strings.TrimSpace(v) == "30300"
		}
	}
	return false
}

// writeZipEntry writes one file counting bytes actually written, not the declared size.
func writeZipEntry(f *zip.File, dest string, budget int64) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return 0, err
	}
	limit := int64(addonMaxFileBytes)
	if budget < limit {
		limit = budget
	}
	n, copyErr := io.Copy(out, io.LimitReader(rc, limit+1))
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return n, copyErr
	}
	if n > limit {
		return n, fmt.Errorf("the addon zip entry %q is larger than it declares", f.Name)
	}
	return n, nil
}

// ---- Install (swap with rollback) ----

// addonSkipError is a deliberate "do not install" with a reason for the UI.
type addonSkipError struct{ Reason string }

func (e *addonSkipError) Error() string { return e.Reason }

// addonRetryError marks a failure worth retrying at the next hourly check (locked files).
type addonRetryError struct{ msg string }

func (e *addonRetryError) Error() string { return e.msg }

type addonInstallResult struct {
	Installed     bool
	UpToDate      bool
	OldVersion    string
	NewVersion    string
	RestartNeeded bool
	LocalChanges  bool
	BackupPath    string
}

func lstatIsLink(p string) bool {
	fi, err := os.Lstat(p)
	if err != nil {
		return false
	}
	return fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
}

// inspectAddonTarget returns the installed folder and version, or a skip error.
func inspectAddonTarget(addonsDir string) (target, version string, err error) {
	target = filepath.Join(addonsDir, addonFolderName)
	fi, statErr := os.Lstat(target)
	if statErr != nil {
		return target, "", &addonSkipError{"The addon is not installed; download it to install."}
	}
	if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return target, "", &addonSkipError{"The addon folder is a link; update it where it really lives."}
	}
	if !fi.IsDir() {
		return target, "", &addonSkipError{"The addon path is not a folder."}
	}
	// A link above the folder (a junction on AddOns itself is fine; one that leads elsewhere for the
	// addon folder only is not): the real path must equal AddOns' real path plus the folder name.
	realAddons, e1 := filepath.EvalSymlinks(addonsDir)
	realTarget, e2 := filepath.EvalSymlinks(target)
	if e1 != nil || e2 != nil || !strings.EqualFold(filepath.Join(realAddons, addonFolderName), realTarget) {
		return target, "", &addonSkipError{"The addon folder is a link; update it where it really lives."}
	}
	for _, g := range []string{filepath.Join(target, ".git"), filepath.Join(addonsDir, ".git")} {
		if _, err := os.Lstat(g); err == nil {
			return target, "", &addonSkipError{"The addon folder is a git clone; update it with git pull."}
		}
	}
	version = tocVersion(filepath.Join(target, addonTocName))
	if version == "" {
		return target, "", &addonSkipError{"The addon is not installed; download it to install."}
	}
	return target, version, nil
}

type addonManifest struct {
	Version string            `json:"version"`
	Files   map[string]string `json:"files"`
}

func isPreserved(rel string) bool {
	rel = filepath.ToSlash(rel)
	for _, p := range addonPreservedFiles {
		if p == rel {
			return true
		}
	}
	return false
}

// hashTree returns sha256 per file (slash paths), skipping preserved files.
func hashTree(root string) (map[string]string, error) {
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if isPreserved(rel) {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	return out, err
}

func readManifest(p string) (addonManifest, bool) {
	var m addonManifest
	data, err := os.ReadFile(p)
	if err != nil || json.Unmarshal(data, &m) != nil {
		return m, false
	}
	return m, true
}

func sameHashes(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	return copyErr
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0755)
		}
		if !d.Type().IsRegular() {
			return nil // never follow or copy links
		}
		return copyFile(p, filepath.Join(dst, rel))
	})
}

// tocFiles lists the file lines of a .toc (non-empty, non-comment).
func tocFiles(tocPath string) map[string]bool {
	out := map[string]bool{}
	data, err := os.ReadFile(tocPath)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out[strings.ToLower(strings.ReplaceAll(line, `\`, "/"))] = true
	}
	return out
}

// tocAddsFiles is true when the new TOC loads a file the old one did not: WoW reads the TOC file
// list at login, so /reload alone may not pick such files up (reasoned, owner to verify).
func tocAddsFiles(oldToc, newToc string) bool {
	old := tocFiles(oldToc)
	for f := range tocFiles(newToc) {
		if !old[f] {
			return true
		}
	}
	return false
}

type addonInstallParams struct {
	addonsDir    string
	stagingRoot  string // contains WowLogsAddon\ (the extracted release)
	backupRoot   string // <configdir>\addon-backups
	manifestPath string
	version      string // release version
}

// installAddon swaps the staged folder in with rollback. The caller holds addonInstallMu.
func installAddon(p addonInstallParams) (res addonInstallResult, err error) {
	target, oldVersion, err := inspectAddonTarget(p.addonsDir)
	if err != nil {
		return res, err
	}
	res.OldVersion, res.NewVersion = oldVersion, p.version
	if compareVersions(oldVersion, p.version) >= 0 {
		res.UpToDate = true
		return res, nil
	}
	staged := filepath.Join(p.stagingRoot, addonFolderName)
	oldDir := filepath.Join(p.addonsDir, addonOldName)

	res.RestartNeeded = tocAddsFiles(filepath.Join(target, addonTocName), filepath.Join(staged, addonTocName))

	// Manifest of what we ship, taken before the preserved files overwrite the zip's copies.
	shipped, err := hashTree(staged)
	if err != nil {
		return res, err
	}
	if m, ok := readManifest(p.manifestPath); ok && compareVersions(m.Version, oldVersion) == 0 {
		if cur, err := hashTree(target); err == nil && !sameHashes(cur, m.Files) {
			res.LocalChanges = true
		}
	}

	for _, rel := range addonPreservedFiles {
		src := filepath.Join(target, filepath.FromSlash(rel))
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := copyFile(src, filepath.Join(staged, filepath.FromSlash(rel))); err != nil {
			return res, fmt.Errorf("could not carry over %s: %w", rel, err)
		}
	}

	if err := os.RemoveAll(oldDir); err != nil {
		return res, fmt.Errorf("could not clear %s: %w", oldDir, err)
	}
	if err := renameFn(target, oldDir); err != nil {
		return res, swapFailure("could not move the current addon aside", err)
	}
	rollback := func() error {
		// The new folder, if it got in place, goes back to staging; then the old one returns.
		if _, e := os.Lstat(target); e == nil {
			_ = renameFn(target, staged)
		}
		return renameFn(oldDir, target)
	}
	if err := renameFn(staged, target); err != nil {
		if rbErr := rollback(); rbErr != nil {
			return res, fmt.Errorf("update failed (%v) and the old addon could not be restored: restore it manually from %s", err, oldDir)
		}
		return res, swapFailure("could not put the new addon in place", err)
	}
	if got := tocVersion(filepath.Join(target, addonTocName)); compareVersions(got, p.version) != 0 || got == "" {
		if rbErr := rollback(); rbErr != nil {
			return res, fmt.Errorf("the installed addon failed verification and the old addon could not be restored: restore it manually from %s", oldDir)
		}
		return res, fmt.Errorf("the installed addon reports version %q, expected %s; rolled back", got, p.version)
	}

	res.Installed = true
	res.BackupPath = moveToBackup(oldDir, p.backupRoot, oldVersion)
	if m, err := json.MarshalIndent(addonManifest{Version: p.version, Files: shipped}, "", "  "); err == nil {
		_ = os.MkdirAll(filepath.Dir(p.manifestPath), 0755)
		_ = os.WriteFile(p.manifestPath, m, 0644)
	}
	return res, nil
}

func swapFailure(what string, err error) error {
	msg := fmt.Sprintf("%s: %v", what, err)
	if addonWowRunning() {
		msg += " (close WoW to finish the update)"
	}
	return &addonRetryError{msg: msg}
}

// moveToBackup keeps only the newest backup. Never leaves an extra folder in AddOns: if neither a
// rename nor a copy works the old folder is deleted.
func moveToBackup(oldDir, backupRoot, oldVersion string) string {
	dest := filepath.Join(backupRoot, addonFolderName+"-"+oldVersion)
	if err := os.MkdirAll(backupRoot, 0755); err == nil {
		if entries, err := os.ReadDir(backupRoot); err == nil {
			for _, e := range entries {
				_ = os.RemoveAll(filepath.Join(backupRoot, e.Name()))
			}
		}
		if renameFn(oldDir, dest) == nil {
			return dest
		}
		if copyTree(oldDir, dest) == nil {
			_ = os.RemoveAll(oldDir)
			return dest
		}
		_ = os.RemoveAll(dest)
	}
	log.Printf("[Addon] Could not keep a backup of the old addon; removing %s\n", oldDir)
	if err := os.RemoveAll(oldDir); err != nil {
		log.Printf("[Addon] Could not remove %s: %v\n", oldDir, err)
	}
	return ""
}

// recoverInterruptedSwap undoes a swap that died between the two renames.
func recoverInterruptedSwap(addonsDir string) {
	oldDir := filepath.Join(addonsDir, addonOldName)
	target := filepath.Join(addonsDir, addonFolderName)
	if _, err := os.Lstat(oldDir); err != nil {
		return
	}
	if _, err := os.Lstat(target); err != nil {
		if renameFn(oldDir, target) == nil {
			log.Println("[Addon] Restored the addon after an interrupted update")
		}
		return
	}
	_ = os.RemoveAll(oldDir)
}

var addonInstallMu sync.Mutex

type addonUpdateEnv struct {
	addonsDir string
	configDir string
	src       addonSource
	client    *http.Client // download client; nil builds one from src
}

// runAddonUpdate downloads rel and installs it. One install at a time; the version is re-checked
// inside the lock so concurrent triggers collapse into one install.
func runAddonUpdate(env addonUpdateEnv, rel addonRelease) (addonInstallResult, error) {
	addonInstallMu.Lock()
	defer addonInstallMu.Unlock()
	recoverInterruptedSwap(env.addonsDir)
	var res addonInstallResult
	if rel.AssetURL == "" {
		return res, errAddonNoAsset
	}
	_, installed, err := inspectAddonTarget(env.addonsDir)
	if err != nil {
		return res, err
	}
	if compareVersions(installed, rel.Version) >= 0 {
		res.UpToDate, res.OldVersion, res.NewVersion = true, installed, rel.Version
		return res, nil
	}
	client := env.client
	if client == nil {
		client = env.src.newClient(2 * time.Minute)
	}
	dlDir := filepath.Join(env.configDir, addonUpdateDir)
	if err := os.MkdirAll(dlDir, 0755); err != nil {
		return res, err
	}
	zipPath := filepath.Join(dlDir, rel.AssetName)
	defer os.Remove(zipPath)
	if err := downloadAddonZip(client, rel.AssetURL, rel.AssetSize, rel.Digest, zipPath); err != nil {
		return res, retryable(err)
	}
	// Staged next to the addon (same volume => atomic rename); WoW ignores dot folders without a toc.
	stagingRoot := filepath.Join(env.addonsDir, addonStagingName)
	_ = os.RemoveAll(stagingRoot)
	defer os.RemoveAll(stagingRoot)
	if err := extractAddonZip(zipPath, stagingRoot, rel.Version); err != nil {
		return res, err
	}
	return installAddon(addonInstallParams{
		addonsDir:    env.addonsDir,
		stagingRoot:  stagingRoot,
		backupRoot:   filepath.Join(env.configDir, addonBackupDir),
		manifestPath: filepath.Join(env.configDir, addonManifestName),
		version:      rel.Version,
	})
}

// retryable marks network-ish failures so the hourly ticker tries again.
func retryable(err error) error { return &addonRetryError{msg: err.Error()} }

func addonUpdateMessage(res addonInstallResult) string {
	msg := "Addon updated to v" + res.NewVersion
	if res.RestartNeeded {
		msg += " — restart the game"
	} else {
		msg += " — /reload in game"
	}
	return msg
}

func addonUpdateNotice(res addonInstallResult) string {
	if res.LocalChanges && res.BackupPath != "" {
		return "Local changes to the addon files were backed up to " + res.BackupPath
	}
	return ""
}

// ---- App wiring ----

// addonUpdateState is what the UI shows about the last attempt.
type addonUpdateState struct {
	mu          sync.Mutex
	notice      string
	errText     string
	failedFor   string // version a failure was already announced for
	skipForever string // version not retried this run (non-retryable failure)
}

// GetAddonAutoUpdate reports the "Keep addon up to date" setting (default ON).
func (a *App) GetAddonAutoUpdate() bool {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return !a.config.AddonAutoUpdateOff
}

func (a *App) SetAddonAutoUpdate(enabled bool) error {
	a.configMu.Lock()
	a.config.AddonAutoUpdateOff = !enabled
	a.configMu.Unlock()
	return a.saveConfig()
}

func (a *App) addonUpdateEnv() (addonUpdateEnv, error) {
	wow := strings.TrimSpace(a.config.WowDirectory)
	if wow == "" {
		return addonUpdateEnv{}, &addonSkipError{"Choose your WoW folder to update the addon."}
	}
	addonsDir := filepath.Join(wow, "Interface", "AddOns")
	if fi, err := os.Stat(addonsDir); err != nil || !fi.IsDir() {
		return addonUpdateEnv{}, &addonSkipError{"Interface/AddOns was not found in the WoW folder."}
	}
	src, err := addonSourceFromEnv(os.Getenv(addonReleaseEnv))
	if err != nil {
		return addonUpdateEnv{}, err
	}
	return addonUpdateEnv{addonsDir: addonsDir, configDir: filepath.Dir(a.configPath), src: src}, nil
}

// updateAddon runs one update attempt. manual attempts bypass the setting and the failed-version
// memory, and report errors to the caller instead of emitting addon_update_failed.
func (a *App) updateAddon(manual bool) (addonInstallResult, error) {
	st := &a.addonUpd
	env, err := a.addonUpdateEnv()
	if err != nil {
		a.setAddonNotice(err)
		return addonInstallResult{}, err
	}
	rel, relErr := cachedAddonRelease(manual)
	if rel.Version == "" {
		if relErr == nil {
			relErr = fmt.Errorf("no release information yet")
		}
		return addonInstallResult{}, relErr
	}
	if !manual {
		st.mu.Lock()
		blocked := st.skipForever == rel.Version
		st.mu.Unlock()
		if blocked {
			return addonInstallResult{}, nil
		}
	}
	if relErr != nil {
		return addonInstallResult{}, relErr
	}
	res, err := runAddonUpdate(env, rel)
	var skip *addonSkipError
	var retry *addonRetryError
	switch {
	case errors.As(err, &skip):
		log.Printf("[Addon] Update skipped: %s\n", skip.Reason)
		a.setAddonNotice(err)
		return res, err
	case err != nil:
		log.Printf("[Addon] Update to %s failed: %v\n", rel.Version, err)
		st.mu.Lock()
		st.errText = err.Error()
		announce := st.failedFor != rel.Version
		st.failedFor = rel.Version
		if !errors.As(err, &retry) {
			st.skipForever = rel.Version
		}
		st.mu.Unlock()
		if announce && !manual && a.ctx != nil {
			runtime.EventsEmit(a.ctx, "addon_update_failed", map[string]any{"version": rel.Version, "reason": err.Error()})
		}
		return res, err
	}
	if res.Installed {
		log.Printf("[Addon] Updated %s -> %s (backup: %s)\n", res.OldVersion, res.NewVersion, res.BackupPath)
		msg, notice := addonUpdateMessage(res), addonUpdateNotice(res)
		st.mu.Lock()
		st.notice, st.errText, st.failedFor, st.skipForever = msg, "", "", ""
		st.mu.Unlock()
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "addon_updated", map[string]any{
				"version": res.NewVersion, "restartNeeded": res.RestartNeeded, "notice": notice, "message": msg,
			})
		}
		if a.config.DesktopNotifications {
			go func() { _ = showDesktopNotification("WoW Logs addon updated", msg) }()
		}
	}
	return res, nil
}

func (a *App) setAddonNotice(err error) {
	a.addonUpd.mu.Lock()
	defer a.addonUpd.mu.Unlock()
	a.addonUpd.notice = ""
	var skip *addonSkipError
	if errors.As(err, &skip) {
		a.addonUpd.notice = skip.Reason
	}
}

// UpdateAddonNow is the manual "Update now" button; it works even when auto-update is off.
func (a *App) UpdateAddonNow() (string, error) {
	res, err := a.updateAddon(true)
	switch {
	case err != nil:
		return "", err
	case res.Installed:
		msg := addonUpdateMessage(res)
		if n := addonUpdateNotice(res); n != "" {
			msg += ". " + n
		}
		return msg, nil
	default:
		return "The addon is already up to date.", nil
	}
}

// startAddonAutoUpdater checks about 30 s after startup, then hourly, in its own goroutine.
func (a *App) startAddonAutoUpdater() {
	go func() {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		var done <-chan struct{}
		if a.ctx != nil {
			done = a.ctx.Done()
		}
		for {
			select {
			case <-done:
				return
			case <-timer.C:
				a.maybeAutoUpdateAddon()
				timer.Reset(time.Hour)
			}
		}
	}()
}

func (a *App) maybeAutoUpdateAddon() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[Addon] Auto-update panic: %v\n", r)
		}
	}()
	if !a.GetAddonAutoUpdate() {
		return
	}
	_, _ = a.updateAddon(false)
}

// addonUpdateStatus feeds AddonStatus.
func (a *App) addonUpdateStatus() (notice, errText string) {
	a.addonUpd.mu.Lock()
	defer a.addonUpd.mu.Unlock()
	return a.addonUpd.notice, a.addonUpd.errText
}
