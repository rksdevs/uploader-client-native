package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Live logging diagnostics (docs/live-logging-plan.md WP-N6, uploader part): a log file for this
// feature only, apart from uploader.log, so the owner can follow the first real raids.
//
//   - %AppData%/WoWLogsUploader/logs/live/live-uploader.log, opened only while live logging runs.
//   - Every line: ISO timestamp, level, the session id ("-" before a session exists), message.
//   - Rotates at 50 MB to live-uploader.N.log (N grows; rotated files are kept, not deleted by
//     count). A safety cap deletes the oldest rotated files so the folder (rotated files plus the
//     current one) stays under 500 MB: this runs on players' PCs (review 2026-12-07).
//   - Per-chunk / heartbeat lines (DEBUG) are written only with Config.LiveDebugLog on; state
//     changes and errors always.
//   - Never logs an ingest token or the account token: every token the session handles is
//     registered with redact() and replaced in each line before it is written. Player names and
//     log lines may be logged (owner, 2026-12-07).

const (
	liveLogFileBase     = "live-uploader"
	liveLogRotateBytes  = 50 << 20
	liveLogMaxTotalSize = 500 << 20
)

var liveLogRotatedRE = regexp.MustCompile(`^` + liveLogFileBase + `\.(\d+)\.log$`)

type liveLogger struct {
	mu       sync.Mutex
	dir      string
	f        *os.File
	size     int64
	rotateAt int64
	maxTotal int64
	secrets  []string
	now      func() time.Time
}

// newLiveLogger opens (or creates) the live log in dir. A nil logger (dir "") writes nothing.
func newLiveLogger(dir string, now func() time.Time) *liveLogger {
	if dir == "" {
		return nil
	}
	return &liveLogger{dir: dir, rotateAt: liveLogRotateBytes, maxTotal: liveLogMaxTotalSize, now: now}
}

func liveLogDir() string {
	dir, err := diagnosticLogDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "live")
}

func (l *liveLogger) path() string { return filepath.Join(l.dir, liveLogFileBase+".log") }

// redact registers a secret that must never reach the file.
func (l *liveLogger) redact(secret string) {
	if l == nil || len(strings.TrimSpace(secret)) < 8 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.secrets {
		if s == secret {
			return
		}
	}
	l.secrets = append(l.secrets, secret)
}

// Logf writes one line for session sid ("" = none yet).
func (l *liveLogger) Logf(level, sid, format string, args ...any) {
	if l == nil {
		return
	}
	if sid == "" {
		sid = "-"
	}
	msg := fmt.Sprintf(format, args...)
	msg = strings.ReplaceAll(strings.ReplaceAll(msg, "\r\n", " "), "\n", " ")
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.secrets {
		msg = strings.ReplaceAll(msg, s, "[redacted]")
	}
	line := fmt.Sprintf("%s [%s] [session=%s] %s\n", l.now().UTC().Format(time.RFC3339Nano), strings.ToUpper(level), sid, msg)
	if err := l.openLocked(); err != nil {
		return
	}
	if l.size > 0 && l.size+int64(len(line)) > l.rotateAt {
		l.rotateLocked()
		if err := l.openLocked(); err != nil {
			return
		}
	}
	n, _ := l.f.WriteString(line)
	l.size += int64(n)
}

func (l *liveLogger) openLocked() error {
	if l.f != nil {
		return nil
	}
	if err := os.MkdirAll(l.dir, 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	l.f, l.size = f, info.Size()
	return nil
}

// rotateLocked renames the current file to the next free number, then enforces the total cap.
func (l *liveLogger) rotateLocked() {
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	rotated := l.rotatedLocked()
	next := 1
	if len(rotated) > 0 {
		next = rotated[len(rotated)-1].n + 1
	}
	_ = os.Rename(l.path(), filepath.Join(l.dir, fmt.Sprintf("%s.%d.log", liveLogFileBase, next)))
	l.enforceCapLocked()
}

type liveRotatedFile struct {
	n    int
	path string
	size int64
}

// rotatedLocked lists the rotated files, oldest (smallest number) first.
func (l *liveLogger) rotatedLocked() []liveRotatedFile {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return nil
	}
	var out []liveRotatedFile
	for _, e := range entries {
		m := liveLogRotatedRE.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, liveRotatedFile{n: n, path: filepath.Join(l.dir, e.Name()), size: info.Size()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].n < out[j].n })
	return out
}

// enforceCapLocked keeps the rotated files under maxTotal minus one live file, so the folder with
// the current file (which grows to rotateAt) never passes maxTotal.
func (l *liveLogger) enforceCapLocked() {
	if l.maxTotal <= 0 {
		return
	}
	limit := max(l.maxTotal-l.rotateAt, 0)
	rotated := l.rotatedLocked()
	var total int64
	for _, r := range rotated {
		total += r.size
	}
	for i := 0; total > limit && i < len(rotated); i++ {
		if os.Remove(rotated[i].path) == nil {
			total -= rotated[i].size
		}
	}
}

func (l *liveLogger) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}
