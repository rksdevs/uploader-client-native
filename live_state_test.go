package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// liveSessionAt returns a state as saved after the server acked up to ack, for a session that
// started at start in src.
func liveSessionAt(t *testing.T, src []byte, start, ack int64) LiveState {
	t.Helper()
	st := LiveState{SessionID: "sess-1", IngestToken: "tok", StartOffset: start, Server: "Icecrown", Status: "ACTIVE"}
	if err := st.recordLiveAck(bytes.NewReader(src), ack); err != nil {
		t.Fatal(err)
	}
	return st
}

// lineEndAfter returns the offset just after the first "\n" at or after off.
func lineEndAfter(src []byte, off int64) int64 {
	return off + int64(bytes.IndexByte(src[off:], '\n')) + 1
}

func TestRecordLiveAck_fingerprintAndAnchor(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		src := liveTestLog(300, eol)
		start := lineEndAfter(src, 1000)
		ack := lineEndAfter(src, 20000) - start
		st := liveSessionAt(t, src, start, ack)
		if st.AckedOffset != ack || len(st.AnchorHash) != 64 {
			t.Fatalf("ack %d hash %q", st.AckedOffset, st.AnchorHash)
		}
		if len(st.Fingerprint) != tailFingerprintLineCount {
			t.Fatalf("fingerprint has %d lines", len(st.Fingerprint))
		}
		for _, l := range st.Fingerprint {
			if strings.ContainsAny(l, "\r\n") {
				t.Fatalf("eol %q: fingerprint line keeps its line ending: %q", eol, l)
			}
		}
		// Same lines as the auto-upload fingerprint of the file cut at that point.
		want, _, err := fingerprintFromBytes(src[:start+ack], tailFingerprintLineCount)
		if err != nil {
			t.Fatal(err)
		}
		if eol == "\n" && !linesEqual(st.Fingerprint, want) {
			t.Fatalf("fingerprint differs from fingerprintFromBytes")
		}
		// Not at a line end: refused, state unchanged.
		bad := st
		if err := bad.recordLiveAck(bytes.NewReader(src), ack+3); err == nil || bad.AckedOffset != ack {
			t.Fatalf("mid-line ack accepted: %v", err)
		}
	}
}

func TestDecideLiveResume_matchingAnchor(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		src := liveTestLog(400, eol)
		start := lineEndAfter(src, 500)
		ack := lineEndAfter(src, 15000) - start
		st := liveSessionAt(t, src, start, ack)

		// The file grew after the save (raid went on while the app was closed).
		grown := append(append([]byte{}, src...), liveTestLog(50, eol)...)
		d, err := decideLiveResume(st, "ACTIVE", ack, bytes.NewReader(grown))
		if err != nil {
			t.Fatal(err)
		}
		if d.Action != LiveResumeContinue || d.SourceOffset != start+ack || d.SessionOffset != ack || d.StartOffset != start {
			t.Fatalf("eol %q: %+v", eol, d)
		}

		// The server's ack wins: it is behind the saved one (a lost save after a later ack is
		// impossible, but a server restored from an older copy is not) ...
		d, _ = decideLiveResume(st, "PAUSED", ack-100, bytes.NewReader(grown))
		if d.Action != LiveResumeContinue || d.SessionOffset != ack-100 || d.SourceOffset != start+ack-100 {
			t.Fatalf("server ack behind: %+v", d)
		}
		// ... or ahead of it (the ack reply was lost before the state was saved).
		d, _ = decideLiveResume(st, "ACTIVE", ack+200, bytes.NewReader(grown))
		if d.Action != LiveResumeContinue || d.SourceOffset != start+ack+200 {
			t.Fatalf("server ack ahead: %+v", d)
		}
	}
}

// Bytes before the session were cut from the file (another tool trimmed the log's head): the
// saved point moved, the fingerprint finds it and the hash confirms it.
func TestDecideLiveResume_anchorMismatchReanchors(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		src := liveTestLog(400, eol)
		start := lineEndAfter(src, 9000)
		ack := lineEndAfter(src, 20000) - start
		st := liveSessionAt(t, src, start, ack)

		cut := lineEndAfter(src, 3000)
		trimmed := append(append([]byte{}, src[cut:]...), liveTestLog(10, eol)...)
		d, err := decideLiveResume(st, "ACTIVE", ack, bytes.NewReader(trimmed))
		if err != nil {
			t.Fatal(err)
		}
		if d.Action != LiveResumeReanchor || d.StartOffset != start-cut || d.SourceOffset != start+ack-cut || d.SessionOffset != ack {
			t.Fatalf("eol %q: %+v (want start %d)", eol, d, start-cut)
		}

		// Cut past the session's start: the start maps to a negative offset; still fine because
		// only offsets from the ack on are read.
		cut = lineEndAfter(src, start+200)
		trimmed = src[cut:]
		d, _ = decideLiveResume(st, "ACTIVE", ack, bytes.NewReader(trimmed))
		if d.Action != LiveResumeReanchor || d.StartOffset >= 0 || d.SourceOffset != start+ack-cut {
			t.Fatalf("negative start: %+v", d)
		}
	}
}

// The same 15 lines appear twice (a duplicated block): only the copy whose preceding 4 KiB
// hashes to the anchor is taken, last match first.
func TestDecideLiveResume_duplicateFingerprintUsesHash(t *testing.T) {
	src := liveTestLog(400, "\n")
	start := int64(0)
	ack := lineEndAfter(src, 20000)
	st := liveSessionAt(t, src, start, ack)

	// New file: other lines + the fingerprint block alone, then the real content, then the
	// block again. Three fingerprint matches; the first and last have other bytes before them,
	// so only the middle one (inside src) hashes to the anchor.
	block := []byte(strings.Join(st.Fingerprint, "\n") + "\n")
	other := liveTestLog(3, "\n")
	file := append(append(append([]byte{}, other...), block...), src...)
	file = append(file, block...)
	d, err := decideLiveResume(st, "ACTIVE", ack, bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	want := int64(len(other)+len(block)) + ack
	if d.Action != LiveResumeReanchor || d.SourceOffset != want {
		t.Fatalf("%+v, want source %d", d, want)
	}
}

func TestDecideLiveResume_replacedOrTruncatedFile(t *testing.T) {
	src := liveTestLog(300, "\r\n")
	start := lineEndAfter(src, 100)
	ack := lineEndAfter(src, 15000) - start
	st := liveSessionAt(t, src, start, ack)

	// Truncated below the saved point (cleared and re-written by the game).
	d, err := decideLiveResume(st, "ACTIVE", ack, bytes.NewReader(src[:start+ack/2]))
	if err != nil || d.Action != LiveResumeNewSession {
		t.Fatalf("truncated: %+v %v", d, err)
	}
	// Replaced by an unrelated file of the same size.
	other := bytes.ToUpper(src)
	if d, _ = decideLiveResume(st, "ACTIVE", ack, bytes.NewReader(other)); d.Action != LiveResumeNewSession {
		t.Fatalf("replaced: %+v", d)
	}
	// Edited inside the 4 KiB before the ack: the fingerprint lines are intact but the hash is
	// not, so it can never re-anchor (same rule as live_replay).
	edited := append([]byte{}, src...)
	edited[start+ack-3000] = '#'
	if d, _ = decideLiveResume(st, "ACTIVE", ack, bytes.NewReader(edited)); d.Action != LiveResumeNewSession {
		t.Fatalf("edited: %+v", d)
	}
	// Empty file.
	if d, _ = decideLiveResume(st, "ACTIVE", ack, bytes.NewReader(nil)); d.Action != LiveResumeNewSession {
		t.Fatalf("empty: %+v", d)
	}
}

// The server's ack is past the end of the (shortened) file even though the saved point is in
// it: no position to continue from, so a new session.
func TestDecideLiveResume_serverAckPastFile(t *testing.T) {
	src := liveTestLog(200, "\n")
	ack := lineEndAfter(src, 5000)
	st := liveSessionAt(t, src, 0, ack)
	d, _ := decideLiveResume(st, "ACTIVE", int64(len(src))+100, bytes.NewReader(src))
	if d.Action != LiveResumeNewSession {
		t.Fatalf("%+v", d)
	}
}

func TestDecideLiveResume_serverEnded(t *testing.T) {
	src := liveTestLog(200, "\n")
	start := lineEndAfter(src, 100)
	ack := lineEndAfter(src, 6000) - start
	st := liveSessionAt(t, src, start, ack)

	for _, status := range []string{"FINALIZED", "ABANDONED", "ENDING", "FINALIZING", "AWAITING_SELECTION", "FAILED"} {
		d, err := decideLiveResume(st, status, ack, bytes.NewReader(src))
		if err != nil || d.Action != LiveResumeFallback || d.SourceOffset != start+ack {
			t.Fatalf("%s with bytes left: %+v %v", status, d, err)
		}
		d, _ = decideLiveResume(st, status, ack, bytes.NewReader(src[:start+ack]))
		if d.Action != LiveResumeEnded || d.SourceOffset != start+ack {
			t.Fatalf("%s nothing left: %+v", status, d)
		}
	}
	// Ended and the file was replaced: fallback, but the session's end is unknown in this file.
	d, _ := decideLiveResume(st, "FINALIZED", ack, bytes.NewReader(bytes.ToUpper(src)))
	if d.Action != LiveResumeFallback || d.SourceOffset != -1 {
		t.Fatalf("replaced + ended: %+v", d)
	}
}

func TestLiveFingerprintEnds_ignoresUnfinishedLine(t *testing.T) {
	fp := []string{"a", "b"}
	ends, err := liveFingerprintEnds(strings.NewReader("a\r\n\r\nb\r\nx\na\nb"), fp)
	if err != nil {
		t.Fatal(err)
	}
	if len(ends) != 1 || ends[0] != int64(len("a\r\n\r\nb\r\n")) {
		t.Fatalf("ends = %v", ends)
	}
}

func TestLiveStateFile_roundTripAndAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", liveStateFileName)

	if _, ok, err := loadLiveStateFile(path); ok || err != nil {
		t.Fatalf("missing file: ok=%v err=%v", ok, err)
	}
	st := LiveState{SessionID: "sess-1", IngestToken: "tok", TokenExp: 1700000000, StartOffset: 10, AckedOffset: 20,
		AnchorHash: "ab", Fingerprint: []string{"l1"}, Seq: 3, Server: "Icecrown", Status: "ACTIVE", Version: 99}
	if err := saveLiveStateFile(path, st); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind: %v", err)
	}
	got, ok, err := loadLiveStateFile(path)
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	st.Version = liveStateVersion // save always writes the current version
	if got.SessionID != st.SessionID || got.AckedOffset != 20 || got.StartOffset != 10 || got.Seq != 3 ||
		got.Version != liveStateVersion || !linesEqual(got.Fingerprint, st.Fingerprint) || got.TokenExp != st.TokenExp {
		t.Fatalf("round trip: %+v", got)
	}
	// Overwrite (rename over an existing file).
	st.AckedOffset = 40
	if err := saveLiveStateFile(path, st); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = loadLiveStateFile(path); got.AckedOffset != 40 {
		t.Fatalf("overwrite: %+v", got)
	}
	if err := removeLiveStateFile(path); err != nil {
		t.Fatal(err)
	}
	if err := removeLiveStateFile(path); err != nil {
		t.Fatalf("second remove: %v", err)
	}
}

// A state written by another app version: readable enough to end its session, flagged.
func TestLiveStateFile_versionChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, liveStateFileName)
	for _, body := range []string{
		`{"version":2,"sessionId":"s-new","ingestToken":"t2","server":"Lordaeron","futureField":{"x":1}}`,
		`{"sessionId":"s-old","ingestToken":"t0"}`, // no version (0)
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		st, ok, err := loadLiveStateFile(path)
		if !ok || !errors.Is(err, errLiveStateVersion) {
			t.Fatalf("%s: ok=%v err=%v", body, ok, err)
		}
		if st.SessionID == "" || st.IngestToken == "" {
			t.Fatalf("session not readable for a clean end: %+v", st)
		}
	}
	// Corrupt JSON and a state without a session are errors, not sessions.
	for body, want := range map[string]error{`{"version":1`: nil, `{"version":1,"sessionId":"  "}`: errLiveStateEmpty} {
		_ = os.WriteFile(path, []byte(body), 0600)
		_, ok, err := loadLiveStateFile(path)
		if ok || err == nil || (want != nil && !errors.Is(err, want)) {
			t.Fatalf("%s: ok=%v err=%v", body, ok, err)
		}
	}
}

// Restart: save after an ack, load in a "new process", resume against the grown file.
func TestLiveState_resumeAfterRestart(t *testing.T) {
	src := liveTestLog(300, "\r\n")
	start := lineEndAfter(src, 0)
	ack := lineEndAfter(src, 12000) - start
	st := liveSessionAt(t, src, start, ack)
	path := filepath.Join(t.TempDir(), liveStateFileName)
	if err := saveLiveStateFile(path, st); err != nil {
		t.Fatal(err)
	}
	loaded, ok, err := loadLiveStateFile(path)
	if err != nil || !ok {
		t.Fatal(err)
	}
	grown := append(append([]byte{}, src...), liveTestLog(20, "\r\n")...)
	d, err := decideLiveResume(loaded, "ACTIVE", ack, bytes.NewReader(grown))
	if err != nil || d.Action != LiveResumeContinue || d.SourceOffset != start+ack {
		t.Fatalf("%+v %v", d, err)
	}
	raw, err := readChunkAt(bytes.NewReader(grown), d.SourceOffset, 1<<20)
	if err != nil || !bytes.Equal(raw, grown[start+ack:]) {
		t.Fatalf("resumed read: %d bytes, %v", len(raw), err)
	}
}

func TestLiveState_tokenExpired(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	st := LiveState{IngestToken: "t", TokenExp: now.Add(10 * time.Minute).Unix()}
	if st.TokenExpired(now, time.Minute) {
		t.Fatal("valid token reported expired")
	}
	if !st.TokenExpired(now, 15*time.Minute) {
		t.Fatal("token inside the margin should count as expired")
	}
	if !(LiveState{}).TokenExpired(now, 0) {
		t.Fatal("no token should count as expired")
	}
}

// Windows: a reader holding live-state.json (antivirus, indexer) makes the rename fail; the one
// retry after a short delay gets through once it lets go, and a lock that stays fails cleanly.
func TestSaveLiveStateFile_renameRetry(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("rename over an open file only fails on Windows")
	}
	path := filepath.Join(t.TempDir(), liveStateFileName)
	st := LiveState{SessionID: "s", AckedOffset: 1}
	if err := saveLiveStateFile(path, st); err != nil {
		t.Fatal(err)
	}
	old := liveStateRenameRetryDelay
	liveStateRenameRetryDelay = 300 * time.Millisecond
	defer func() { liveStateRenameRetryDelay = old }()

	lock, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(50 * time.Millisecond); lock.Close() }()
	st.AckedOffset = 2
	if err := saveLiveStateFile(path, st); err != nil {
		t.Fatalf("retry did not get through: %v", err)
	}
	if got, _, _ := loadLiveStateFile(path); got.AckedOffset != 2 {
		t.Fatalf("saved %+v", got)
	}

	liveStateRenameRetryDelay = 10 * time.Millisecond
	lock, err = os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	st.AckedOffset = 3
	if err := saveLiveStateFile(path, st); err == nil {
		t.Fatal("save succeeded while the file stayed locked")
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file left after a failed save: %v", err)
	}
	lock.Close()
	if got, _, _ := loadLiveStateFile(path); got.AckedOffset != 2 {
		t.Fatalf("previous state lost: %+v", got)
	}
}

// Ended session and a replaced file: SourceOffset -1 (tail must not move) whatever the sizes;
// a replaced file SHORTER than the old ack is still a fallback, an empty one is ended.
func TestDecideLiveResume_serverEndedReplacedFile(t *testing.T) {
	src := liveTestLog(200, "\n")
	ack := lineEndAfter(src, 6000)
	st := liveSessionAt(t, src, 0, ack)
	short := bytes.ToUpper(src[:ack/2])
	d, err := decideLiveResume(st, "FINALIZED", ack, bytes.NewReader(short))
	if err != nil || d.Action != LiveResumeFallback || d.SourceOffset != -1 {
		t.Fatalf("short replaced: %+v %v", d, err)
	}
	if d, _ = decideLiveResume(st, "FINALIZED", ack, bytes.NewReader(nil)); d.Action != LiveResumeEnded || d.SourceOffset != -1 {
		t.Fatalf("empty: %+v", d)
	}
}
