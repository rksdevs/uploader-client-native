package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Live session state (docs/live-logging-spec.md §5.1a, plan WP-U1). Saved to live-state.json
// after every ack, so an app restart (or crash) resumes the same session. The resume rules
// mirror the server repo's reference client, cmd/live_replay/resume.go; keep the two in step.
//
// Offsets: StartOffset is the SOURCE file offset where the session's byte stream begins;
// AckedOffset is session-relative (what the server holds). The next chunk is read from the source
// at StartOffset+AckedOffset and sent with X-Byte-Offset = AckedOffset.

const (
	liveStateFileName = "live-state.json"
	// liveStateVersion: bump when the saved format changes meaning. migrateLiveState reads the
	// versions it knows; any other version is handed back with errLiveStateVersion so the caller
	// can still end that session (its SessionID and token are readable) and start clean
	// (spec §5.1a #10).
	liveStateVersion = 1
	// liveAnchorSize: AnchorHash covers this many bytes before the saved point.
	liveAnchorSize = 4096
	// liveTailLinesReadBack: how far back the fingerprint lines are read.
	liveTailLinesReadBack = 256 << 10
)

var (
	errLiveStateVersion = errors.New("live state version not supported")
	errLiveStateEmpty   = errors.New("live state has no session")
)

// LiveState is live-state.json.
type LiveState struct {
	Version     int    `json:"version"`
	SessionID   string `json:"sessionId"`
	IngestToken string `json:"ingestToken"`
	TokenExp    int64  `json:"tokenExp"` // unix seconds
	// StartOffset: source offset of the session's byte 0. May become negative after a re-anchor
	// when bytes before the session start were cut from the file (only offsets from the ack on
	// are ever read).
	StartOffset int64 `json:"startOffset"`
	AckedOffset int64 `json:"ackedOffset"` // session-relative
	// AnchorHash: hex SHA-256 of the liveAnchorSize bytes of the SOURCE file before
	// StartOffset+AckedOffset (fewer at the file start).
	AnchorHash string `json:"anchorHash"`
	// Fingerprint: the last tailFingerprintLineCount non-empty lines before the saved point,
	// used only to re-anchor (as findTailSplitOffset does) when the anchor does not match.
	Fingerprint []string `json:"fingerprint,omitempty"`
	Seq         int      `json:"seq"`
	Server      string   `json:"server"`
	Status      string   `json:"status"` // last status the server reported (ACTIVE, PAUSED, …)
	LogPath     string   `json:"logPath,omitempty"`
	UpdatedAt   string   `json:"updatedAt,omitempty"`
}

// SourcePoint is the saved source offset: StartOffset + AckedOffset.
func (s LiveState) SourcePoint() int64 { return s.StartOffset + s.AckedOffset }

// TokenExpired reports whether the ingest token is expired or expires within margin.
func (s LiveState) TokenExpired(now time.Time, margin time.Duration) bool {
	if s.IngestToken == "" || s.TokenExp <= 0 {
		return true
	}
	return !now.Add(margin).Before(time.Unix(s.TokenExp, 0))
}

// recordLiveAck moves the state to a new server ack: the anchor hash and fingerprint are taken
// from the source file at StartOffset+ack, which must be just after a "\n" (chunks end in one).
func (s *LiveState) recordLiveAck(src io.ReaderAt, ack int64) error {
	if ack < 0 {
		return fmt.Errorf("live state: negative ack %d", ack)
	}
	point := s.StartOffset + ack
	if point < 0 {
		return fmt.Errorf("live state: ack %d is before the start of the file (start %d)", ack, s.StartOffset)
	}
	hash, err := liveAnchorHash(src, point)
	if err != nil {
		return err
	}
	lines, err := liveTailLines(src, point, tailFingerprintLineCount)
	if err != nil {
		return err
	}
	s.AckedOffset = ack
	s.AnchorHash = hash
	s.Fingerprint = lines
	return nil
}

// liveAnchorHash hashes the liveAnchorSize bytes of src before end (fewer when end is smaller).
// The file must reach end.
func liveAnchorHash(src io.ReaderAt, end int64) (string, error) {
	if end < 0 {
		return "", fmt.Errorf("live anchor: negative offset %d", end)
	}
	start := max(0, end-liveAnchorSize)
	buf := make([]byte, end-start)
	n, err := src.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if n < len(buf) {
		return "", fmt.Errorf("live anchor: file is shorter than offset %d", end)
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]), nil
}

// liveTailLines returns up to n non-empty lines (line endings removed) that end exactly at end,
// which must be just after a "\n" (or 0). Reads at most liveTailLinesReadBack bytes back; a line
// cut by that limit is left out. Same line form as readTailFingerprint (CR stripped).
func liveTailLines(src io.ReaderAt, end int64, n int) ([]string, error) {
	if end <= 0 || n <= 0 {
		return nil, nil
	}
	start := max(0, end-liveTailLinesReadBack)
	buf := make([]byte, end-start)
	read, err := src.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if read < len(buf) {
		return nil, fmt.Errorf("live fingerprint: file is shorter than offset %d", end)
	}
	if buf[len(buf)-1] != '\n' {
		return nil, fmt.Errorf("live fingerprint: offset %d is not at a line end", end)
	}
	if start > 0 {
		// The first line may be cut by the read window: drop it.
		i := bytes.IndexByte(buf, '\n')
		buf = buf[i+1:]
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(string(buf), "\n"), "\n") {
		if l = strings.TrimRight(l, "\r"); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out, nil
}

// liveFingerprintEnds returns the offset just after EVERY place the fingerprint lines occur in r
// as consecutive non-empty lines (blank lines between them skipped, as in
// findFingerprintEndOffset). Only lines ending in "\n" count, so a match never ends inside a
// line the game is still writing. Offsets come from the bytes read, so CRLF files stay exact.
func liveFingerprintEnds(r io.Reader, fp []string) ([]int64, error) {
	if len(fp) == 0 {
		return nil, nil
	}
	br := bufio.NewReaderSize(r, 1<<20)
	var (
		off    int64
		window []string
		ends   []int64
	)
	for {
		raw, err := br.ReadString('\n')
		off += int64(len(raw))
		if strings.HasSuffix(raw, "\n") {
			if line := strings.TrimRight(raw, "\r\n"); strings.TrimSpace(line) != "" {
				window = append(window, line)
				if len(window) > len(fp) {
					window = window[1:]
				}
				if len(window) == len(fp) && linesEqual(window, fp) {
					ends = append(ends, off)
				}
			}
		}
		if err == io.EOF {
			return ends, nil
		}
		if err != nil {
			return ends, err
		}
	}
}

// LiveResumeAction is what the session loop does after the resume check.
type LiveResumeAction string

const (
	// Continue the session: the file is the one the session read.
	LiveResumeContinue LiveResumeAction = "continue"
	// Continue the session on a new offset mapping: the saved point moved in the file.
	LiveResumeReanchor LiveResumeAction = "reanchor"
	// The file was replaced or edited: end the session (FILE_REPLACED, the server finalizes what
	// it has) and start a new one from the new file's baseline.
	LiveResumeNewSession LiveResumeAction = "new-session"
	// The server no longer takes chunks and bytes were never sent: they go through the normal
	// upload path (spec §5.1a step 4).
	LiveResumeFallback LiveResumeAction = "fallback"
	// The server no longer takes chunks and nothing is left to send.
	LiveResumeEnded LiveResumeAction = "ended"
)

// LiveResumeDecision: on continue/reanchor, read the source from SourceOffset and send it as
// session offset SessionOffset; the session's start is now StartOffset.
type LiveResumeDecision struct {
	Action        LiveResumeAction
	StartOffset   int64
	SessionOffset int64
	SourceOffset  int64
	Reason        string
}

// liveAnchorMatches reports whether the file reaches point and the bytes before it hash to the
// state's AnchorHash.
func liveAnchorMatches(st LiveState, src liveSourceFile, point int64) (bool, error) {
	if point < 0 || src.Size() < point || st.AnchorHash == "" {
		return false, nil
	}
	h, err := liveAnchorHash(src, point)
	if err != nil {
		return false, err
	}
	return h == st.AnchorHash, nil
}

// liveSourceFile is the log the resume check reads.
type liveSourceFile interface {
	io.ReaderAt
	Size() int64
}

// liveStatusAcceptsChunks: only ACTIVE and PAUSED sessions take ingest (live_service
// Status.acceptsChunks); every other status answers 410 SESSION_ENDED.
func liveStatusAcceptsChunks(status string) bool {
	return status == "ACTIVE" || status == "PAUSED"
}

// decideLiveResume is the resume procedure's file check (spec §5.1a steps 2-4; reference
// cmd/live_replay/resume.go DecideResume). serverStatus/serverAck come from the session status
// call; the server's ack wins over the saved one. The gateway's "gone" answer reports status
// ABANDONED, so it lands in fallback/ended like any other ended session.
//
//  1. Server no longer takes chunks → fallback when bytes are left after the server's ack, else
//     ended. SourceOffset is then the session's end in THIS file, for
//     advanceTailFingerprintToOffset, only when the anchor still confirms the file. When the
//     file was replaced or edited it is -1: U2 must NOT move the tail state (there is no point
//     in this file the session's bytes end at), and "bytes left" cannot be computed from the
//     session's offsets, so any non-empty file is a fallback that the normal upload path (with
//     its own tail state and fingerprint search) decides on.
//  2. Anchor check at the SAVED point (the only point the hash belongs to): the file reaches it
//     and the bytes before it hash to AnchorHash → continue at StartOffset + server ack, if the
//     file reaches that.
//  3. Otherwise re-anchor: every fingerprint match end E, last first, is accepted when the bytes
//     before E hash to AnchorHash; then StartOffset' = E − saved AckedOffset (may be negative)
//     and the session continues at StartOffset' + server ack, if that lies inside the file.
//  4. Still no match → new-session.
func decideLiveResume(st LiveState, serverStatus string, serverAck int64, src liveSourceFile) (LiveResumeDecision, error) {
	size := src.Size()
	saved := st.SourcePoint()
	if !liveStatusAcceptsChunks(serverStatus) {
		// SourceOffset = where the session's bytes end in this file (for
		// advanceTailFingerprintToOffset), or -1 when the anchor no longer confirms the file.
		end := int64(-1)
		if ok, err := liveAnchorMatches(st, src, saved); err != nil {
			return LiveResumeDecision{}, err
		} else if at := st.StartOffset + serverAck; ok && at >= 0 && at <= size {
			end = at
		}
		if end < 0 {
			// The file is not the one the session read: the session's offsets mean nothing in
			// it, so whatever it holds is left to the normal upload path and its tail state.
			if size > 0 {
				return LiveResumeDecision{Action: LiveResumeFallback, StartOffset: st.StartOffset, SessionOffset: serverAck, SourceOffset: -1,
					Reason: fmt.Sprintf("session is %s and the file was replaced or edited: leave the tail state as it is; the normal upload path sends the file", serverStatus)}, nil
			}
		} else if left := size - end; left > 0 {
			return LiveResumeDecision{Action: LiveResumeFallback, StartOffset: st.StartOffset, SessionOffset: serverAck, SourceOffset: end,
				Reason: fmt.Sprintf("session is %s and %d bytes were never sent: they go through the normal upload path", serverStatus, left)}, nil
		}
		return LiveResumeDecision{Action: LiveResumeEnded, StartOffset: st.StartOffset, SessionOffset: serverAck, SourceOffset: end,
			Reason: "session is " + serverStatus + " and nothing is left to send"}, nil
	}
	ok, err := liveAnchorMatches(st, src, saved)
	if err != nil {
		return LiveResumeDecision{}, err
	}
	if at := st.StartOffset + serverAck; ok && at >= 0 && size >= at {
		return LiveResumeDecision{Action: LiveResumeContinue, StartOffset: st.StartOffset, SessionOffset: serverAck, SourceOffset: at,
			Reason: fmt.Sprintf("anchor matches at the saved point; server ack %d (saved %d)", serverAck, st.AckedOffset)}, nil
	}
	ends, err := liveFingerprintEnds(io.NewSectionReader(src, 0, size), st.Fingerprint)
	if err != nil {
		return LiveResumeDecision{}, err
	}
	for i := len(ends) - 1; i >= 0; i-- {
		e := ends[i]
		h, err := liveAnchorHash(src, e)
		if err != nil {
			return LiveResumeDecision{}, err
		}
		if h != st.AnchorHash {
			continue
		}
		start := e - st.AckedOffset
		at := start + serverAck
		if at < 0 || size < at {
			continue
		}
		return LiveResumeDecision{Action: LiveResumeReanchor, StartOffset: start, SessionOffset: serverAck, SourceOffset: at,
			Reason: fmt.Sprintf("saved point moved from %d to %d", saved, e)}, nil
	}
	return LiveResumeDecision{Action: LiveResumeNewSession,
		Reason: "anchor not found: the file was replaced or edited; end this session (FILE_REPLACED) and start a new one"}, nil
}

// --- persistence ---

func (a *App) liveStatePath() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(configDir, "WoWLogsUploader", liveStateFileName)
}

// saveLiveStateFile writes the state atomically (temp file + rename), always as the current
// version, so a crash mid-write never leaves a half file.
func saveLiveStateFile(path string, st LiveState) error {
	if path == "" {
		return fmt.Errorf("could not resolve live state path")
	}
	st.Version = liveStateVersion
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := writeFileSynced(tmp, data, 0600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		// An antivirus scanner or the search indexer can hold the target open for a moment on
		// Windows: try once more before giving up (the previous state stays valid meanwhile).
		time.Sleep(liveStateRenameRetryDelay)
		if err = os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
}

// liveStateRenameRetryDelay is the wait before the one rename retry in saveLiveStateFile.
var liveStateRenameRetryDelay = 100 * time.Millisecond

// writeFileSynced writes data and flushes it to disk before closing, so the rename that follows
// never publishes a file whose contents are still only in the OS cache (power loss mid-raid).
func writeFileSynced(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// loadLiveStateFile reads live-state.json. A missing file gives ok=false and no error.
// errLiveStateVersion comes back WITH the decoded state (SessionID, IngestToken, Server are
// readable in every version) so the caller can end that session cleanly.
//
// What WP-U2 does with each answer:
//   - ok, no error: run the resume procedure (status call, then decideLiveResume).
//   - errLiveStateVersion (ok=true): end that session (POST …/sessions/{id}/end, reason
//     USER_END, with the account token: the ingest token may be stale), remove the file, and
//     let the normal flow start a new session; the tail state is not moved.
//   - any other error (ok=false: corrupt JSON, no session id, unreadable file): the session
//     cannot be identified from the file. Log it, remove the file and start as if there was
//     none; the tail state is not moved, so no bytes are lost. If the server still has this
//     device's session open, the next create answers 200 resumed:true (same account and realm)
//     and U2 continues from session.startOffset + session.ackedOffset, or the server ends it.
func loadLiveStateFile(path string) (st LiveState, ok bool, err error) {
	if path == "" {
		return LiveState{}, false, fmt.Errorf("could not resolve live state path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return LiveState{}, false, nil
		}
		return LiveState{}, false, err
	}
	st, err = decodeLiveState(data)
	if err != nil && !errors.Is(err, errLiveStateVersion) {
		return LiveState{}, false, err
	}
	return st, true, err
}

// decodeLiveState parses and migrates a saved state.
func decodeLiveState(data []byte) (LiveState, error) {
	var st LiveState
	if err := json.Unmarshal(data, &st); err != nil {
		return LiveState{}, fmt.Errorf("live state: %w", err)
	}
	if strings.TrimSpace(st.SessionID) == "" {
		return LiveState{}, errLiveStateEmpty
	}
	return migrateLiveState(st)
}

// migrateLiveState brings a known older version up to liveStateVersion. Only version 1 exists.
func migrateLiveState(st LiveState) (LiveState, error) {
	switch st.Version {
	case liveStateVersion:
		return st, nil
	default:
		return st, fmt.Errorf("%w: %d (this app reads %d)", errLiveStateVersion, st.Version, liveStateVersion)
	}
}

// removeLiveStateFile deletes live-state.json (session over). Missing is fine.
func removeLiveStateFile(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(path + ".tmp")
	return nil
}
