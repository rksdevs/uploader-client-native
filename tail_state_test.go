package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTestLog(t *testing.T, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), combatLogFileName)
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The file grew after the live session: the tail moves to the session's end, not to EOF, so
// auto-upload still sends the bytes written after it.
func TestTailStateAdvancedToOffset_grownFileKeepsLaterBytesPending(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		session := liveTestLog(200, eol)
		later := liveTestLog(30, eol)
		path := writeTestLog(t, append(append([]byte{}, session...), later...))
		end := int64(len(session))

		state := TailState{BaselineEstablishedAt: "2026-12-01T00:00:00Z", TailFingerprint: []string{"old"}, LastByteOffset: 10, SourceFileSize: 10}
		now := time.Date(2026, 12, 7, 22, 0, 0, 0, time.UTC)
		next, err := tailStateAdvancedToOffset(path, end, state, now)
		if err != nil {
			t.Fatal(err)
		}
		if next.LastByteOffset != end || next.SourceFileSize != end || next.LastUploadAt != "2026-12-07T22:00:00Z" {
			t.Fatalf("eol %q: %+v", eol, next)
		}
		if len(next.TailFingerprint) != tailFingerprintLineCount {
			t.Fatalf("fingerprint %d lines", len(next.TailFingerprint))
		}

		// Auto-upload's split lands exactly at the session end.
		split, err := findTailSplitOffset(path, next)
		if err != nil || split.SplitOffset != end || split.Reanchored {
			t.Fatalf("eol %q: split %+v err %v, want %d", eol, split, err, end)
		}
		// A restart must not jump the tail to EOF (legacy-baseline rule in reconcile).
		reconciled := next
		if err := reconcileTailStateOnStartup(path, &reconciled); err != nil {
			t.Fatal(err)
		}
		if reconciled.LastByteOffset != end {
			t.Fatalf("eol %q: reconcile moved the tail to %d", eol, reconciled.LastByteOffset)
		}
		// Pending bytes are exactly the later lines.
		act, _ := computeCombatLogActivity(path, next)
		if act.PendingBytes != int64(len(later)) {
			t.Fatalf("pending %d, want %d", act.PendingBytes, len(later))
		}
	}
}

func TestTailStateAdvancedToOffset_rejectsBadOffsets(t *testing.T) {
	content := liveTestLog(20, "\n")
	path := writeTestLog(t, content)
	state := TailState{BaselineEstablishedAt: "x"}
	for _, off := range []int64{0, -1, int64(len(content)) + 1, 5 /* mid-line */} {
		got, err := tailStateAdvancedToOffset(path, off, state, time.Now())
		if err == nil {
			t.Errorf("offset %d accepted", off)
		}
		if got.LastByteOffset != state.LastByteOffset {
			t.Errorf("offset %d changed the state", off)
		}
	}
	if _, err := tailStateAdvancedToOffset(filepath.Join(t.TempDir(), "missing.txt"), 10, state, time.Now()); err == nil {
		t.Error("missing file accepted")
	}
}

// A tail already past the session end in this same file is kept (never moves back).
func TestTailStateAdvancedToOffset_doesNotMoveBack(t *testing.T) {
	content := liveTestLog(100, "\n")
	path := writeTestLog(t, content)
	fp, _, err := fingerprintFromBytes(content, tailFingerprintLineCount)
	if err != nil {
		t.Fatal(err)
	}
	state := TailState{BaselineEstablishedAt: "x", TailFingerprint: fp, LastByteOffset: int64(len(content)), SourceFileSize: int64(len(content))}
	end := int64(bytes.IndexByte(content[2000:], '\n') + 2001)
	got, err := tailStateAdvancedToOffset(path, end, state, time.Now())
	if err != nil || got.LastByteOffset != int64(len(content)) {
		t.Fatalf("moved back to %d (%v)", got.LastByteOffset, err)
	}
}

func TestAdvanceTailFingerprintToOffset_savesAndSkipsWithoutBaseline(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("AppData", cfg)         // os.UserConfigDir on Windows
	t.Setenv("XDG_CONFIG_HOME", cfg) // Linux
	t.Setenv("HOME", cfg)            // macOS
	a := &App{}
	if a.tailStatePath() == "" || !filepath.IsAbs(a.tailStatePath()) {
		t.Skip("no config dir")
	}
	content := liveTestLog(50, "\r\n")
	path := writeTestLog(t, content)
	end := int64(len(content))

	// No baseline: nothing saved (same rule as advanceTailFingerprintFromLog).
	if err := a.advanceTailFingerprintToOffset(path, end); err != nil {
		t.Fatal(err)
	}
	if st, _ := a.loadTailState(); st.LastByteOffset != 0 {
		t.Fatalf("saved without a baseline: %+v", st)
	}

	if err := a.saveTailState(TailState{BaselineEstablishedAt: "2026-12-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if err := a.advanceTailFingerprintToOffset(path, end); err != nil {
		t.Fatal(err)
	}
	st, err := a.loadTailState()
	if err != nil || st.LastByteOffset != end || st.SourceFileSize != end || len(st.TailFingerprint) == 0 {
		t.Fatalf("%+v %v", st, err)
	}
}
