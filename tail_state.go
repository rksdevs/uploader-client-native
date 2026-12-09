package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const tailStateFileName = "tail-state.json"

// TailState tracks where the auto-upload tail last synced with the source combat log.
type TailState struct {
	TailFingerprint       []string `json:"tailFingerprint"`
	LastByteOffset        int64    `json:"lastByteOffset"`
	SourceFileSize        int64    `json:"sourceFileSize"`
	SourceFileMtimeUnix   int64    `json:"sourceFileMtimeUnix"`
	LastUploadAt          string   `json:"lastUploadAt,omitempty"`
	LastPreprocessID      int      `json:"lastPreprocessId,omitempty"`
	BaselineEstablishedAt string   `json:"baselineEstablishedAt,omitempty"`

	// Where the last manual upload ended ("new since last upload").
	ManualFingerprint []string `json:"manualFingerprint,omitempty"`
	ManualOffset      int64    `json:"manualOffset,omitempty"`

	// An auto-upload whose jobs were still running when the app stopped watching them.
	PendingPreprocessID int    `json:"pendingPreprocessId,omitempty"`
	PendingStagingPath  string `json:"pendingStagingPath,omitempty"`
	PendingSourcePath   string `json:"pendingSourcePath,omitempty"`
}

func (a *App) tailStatePath() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(configDir, "WoWLogsUploader", tailStateFileName)
}

func (a *App) loadTailState() (TailState, error) {
	path := a.tailStatePath()
	if path == "" {
		return TailState{}, fmt.Errorf("could not resolve tail state path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return TailState{}, nil
		}
		return TailState{}, err
	}
	var state TailState
	if err := json.Unmarshal(data, &state); err != nil {
		return TailState{}, err
	}
	return state, nil
}

func (a *App) saveTailState(state TailState) error {
	path := a.tailStatePath()
	if path == "" {
		return fmt.Errorf("could not resolve tail state path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func (a *App) hasTailBaseline() bool {
	state, err := a.loadTailState()
	if err != nil {
		return false
	}
	return state.BaselineEstablishedAt != "" && len(state.TailFingerprint) > 0
}

// advanceTailFingerprintToOffset moves the auto-upload tail to endOffset (a live session's end in
// the source file, LL-D11) instead of to the end of the file like advanceTailFingerprintFromLog:
// the file may have grown after the session, and those bytes must still go through auto-upload.
func (a *App) advanceTailFingerprintToOffset(logPath string, endOffset int64) error {
	state, err := a.loadTailState()
	if err != nil {
		return err
	}
	if state.BaselineEstablishedAt == "" {
		return nil
	}
	next, err := tailStateAdvancedToOffset(logPath, endOffset, state, time.Now())
	if err != nil {
		return err
	}
	return a.saveTailState(next)
}

// tailStateAdvancedToOffset returns state with its tail at endOffset of logPath: the fingerprint
// is the last tailFingerprintLineCount non-empty lines before endOffset, which must be at a line
// end. SourceFileSize is set to endOffset, not the file size: reconcileTailStateOnStartup treats
// LastByteOffset < SourceFileSize as a legacy baseline and would jump to SourceFileSize, skipping
// the bytes after the session. A tail already past endOffset in this same file is kept (moving
// back would only re-send lines; the server drops duplicates, but there is no need).
func tailStateAdvancedToOffset(logPath string, endOffset int64, state TailState, now time.Time) (TailState, error) {
	file, err := os.Open(logPath)
	if err != nil {
		return state, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return state, err
	}
	if endOffset <= 0 || endOffset > info.Size() {
		return state, fmt.Errorf("tail advance: offset %d outside the file (size %d)", endOffset, info.Size())
	}
	if state.LastByteOffset > endOffset && state.LastByteOffset <= info.Size() &&
		tailEndsAtOffset(logPath, state.TailFingerprint, state.LastByteOffset) && len(state.TailFingerprint) > 0 {
		return state, nil
	}
	lines, err := liveTailLines(file, endOffset, tailFingerprintLineCount)
	if err != nil {
		return state, err
	}
	if len(lines) == 0 {
		return state, fmt.Errorf("tail advance: no lines before offset %d", endOffset)
	}
	state.TailFingerprint = lines
	state.LastByteOffset = endOffset
	state.SourceFileSize = endOffset
	state.SourceFileMtimeUnix = info.ModTime().Unix()
	state.LastUploadAt = now.UTC().Format(time.RFC3339)
	return state, nil
}
