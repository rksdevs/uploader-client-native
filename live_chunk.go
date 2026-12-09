package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
)

// Live logging chunks (docs/live-logging-spec.md §5.1 "Chunks", plan WP-U1).
//
// One ingest request = one chunk: whole lines of the source log (cut at the last "\n", never a
// half line), sent as exactly ONE gzip member. live_service (cmd/live_service/ingest.go
// decodeChunk) rejects a body with a second member or trailing bytes, a length that differs
// from X-Byte-Length, or content that does not end in "\n".
//
// Headers: X-Live-Token, X-Byte-Offset (session-relative start of the chunk), X-Byte-Length
// (DECOMPRESSED length), X-Seq (the uploader's counter, only logged by the server).
const (
	// liveMaxChunkGzipBytes is the server's compressed body cap (live_service maxCompressedBody,
	// gateway config maxChunkBytes 4194304).
	liveMaxChunkGzipBytes = 4 << 20
	// liveMaxChunkRawBytes is the server's decompressed cap (live_service maxDecompressedChunk).
	liveMaxChunkRawBytes = 32 << 20
	// liveDefaultBatchRawBytes is how much raw log one request reads at most (live_replay
	// -max-batch, 4 MiB raw). Combat log text compresses about 10x, so this stays far below the
	// 4 MiB gzip cap; buildChunk still checks it.
	liveDefaultBatchRawBytes = 4 << 20
)

var (
	// errLiveLineTooLong: the read window is full and holds no "\n", so no whole line fits.
	errLiveLineTooLong = errors.New("live chunk: no line end within the read window")
	// errLiveChunkTooLarge: even one line compresses to more than the server accepts.
	errLiveChunkTooLarge = errors.New("live chunk: a single line is over the server's chunk cap")
	// errLiveSourceTruncated: the read offset is past the end of the file (it shrank or was
	// replaced); the session loop runs the resume check (decideLiveResume).
	errLiveSourceTruncated = errors.New("live chunk: offset is past the end of the file")
	// errLiveNoLineStart: alignLiveStartOffset found no line start in its read-back window.
	errLiveNoLineStart = errors.New("live chunk: no line start near the offset")
)

// LiveChunk is one ingest request body plus the values for its headers.
type LiveChunk struct {
	SessionOffset int64  // X-Byte-Offset: where Raw starts in the session's byte stream
	Raw           []byte // whole lines, ends in "\n"; len(Raw) is X-Byte-Length
	Gzip          []byte // exactly one gzip member holding Raw
	Seq           int    // X-Seq
}

// RawLength is the X-Byte-Length value.
func (c LiveChunk) RawLength() int64 { return int64(len(c.Raw)) }

// EndOffset is the session ack the server returns once this chunk is stored.
func (c LiveChunk) EndOffset() int64 { return c.SessionOffset + int64(len(c.Raw)) }

// Headers returns the ingest headers for this chunk (the token is added by the caller).
func (c LiveChunk) Headers() map[string]string {
	return map[string]string{
		"X-Byte-Offset": strconv.FormatInt(c.SessionOffset, 10),
		"X-Byte-Length": strconv.Itoa(len(c.Raw)),
		"X-Seq":         strconv.Itoa(c.Seq),
		"Content-Type":  "application/octet-stream",
	}
}

// cutAtLastNewline returns data up to and including its last "\n", or nil when it has none.
// A CRLF line ends in "\r\n", so its "\r" always stays with its line.
func cutAtLastNewline(data []byte) []byte {
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		return nil
	}
	return data[:i+1]
}

// readChunkAt reads up to limit bytes of src starting at srcOffset with ReadAt (byte-exact: the
// offsets are the file's own bytes, so CRLF files stay exact) and returns only whole lines.
// It returns nil (no error) when there is no complete line yet: the partial line goes with a
// later read. errLiveLineTooLong means the window was full and had no "\n".
//
// The read is clamped to the bytes the source holds after srcOffset when its size is known
// (*os.File via Stat, or anything with Size() such as bytes.Reader / io.SectionReader), so a
// 250 ms poll with a 4 MiB limit allocates only the new bytes. With a known size, srcOffset past
// the end returns errLiveSourceTruncated (the file shrank under the session: resume check).
func readChunkAt(src io.ReaderAt, srcOffset, limit int64) ([]byte, error) {
	if srcOffset < 0 {
		return nil, fmt.Errorf("live chunk: negative offset %d", srcOffset)
	}
	if limit <= 0 {
		return nil, nil
	}
	if limit > liveMaxChunkRawBytes {
		limit = liveMaxChunkRawBytes
	}
	window := limit
	if size, ok, err := liveSourceSize(src); err != nil {
		return nil, err
	} else if ok {
		if srcOffset > size {
			return nil, fmt.Errorf("%w: offset %d, file size %d", errLiveSourceTruncated, srcOffset, size)
		}
		window = min(limit, size-srcOffset)
		if window == 0 {
			return nil, nil
		}
	}
	buf := make([]byte, window)
	n, err := src.ReadAt(buf, srcOffset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	buf = buf[:n]
	out := cutAtLastNewline(buf)
	if out == nil && int64(n) == limit {
		return nil, errLiveLineTooLong
	}
	return out, nil
}

// liveSourceSize returns src's size when it can tell it.
func liveSourceSize(src io.ReaderAt) (int64, bool, error) {
	switch s := src.(type) {
	case interface{ Size() int64 }:
		return s.Size(), true, nil
	case interface{ Stat() (os.FileInfo, error) }:
		info, err := s.Stat()
		if err != nil {
			return 0, false, err
		}
		return info.Size(), true, nil
	}
	return 0, false, nil
}

// gzipMember compresses raw as one gzip member.
func gzipMember(raw []byte) ([]byte, error) {
	var gz bytes.Buffer
	zw, err := gzip.NewWriterLevel(&gz, gzip.DefaultCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return gz.Bytes(), nil
}

// buildChunk compresses raw (whole lines, ends in "\n") as one gzip member of at most
// liveMaxChunkGzipBytes. When it compresses larger, the chunk is cut at a line end about half
// way and tried again, so the returned chunk may hold fewer bytes than raw: send the rest in the
// next chunk (from chunk.EndOffset()).
func buildChunk(raw []byte, sessionOffset int64, seq int) (LiveChunk, error) {
	if sessionOffset < 0 {
		return LiveChunk{}, fmt.Errorf("live chunk: negative session offset %d", sessionOffset)
	}
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		return LiveChunk{}, errors.New("live chunk: raw must be whole lines ending in \\n")
	}
	if len(raw) > liveMaxChunkRawBytes {
		raw = cutAtLastNewline(raw[:liveMaxChunkRawBytes])
		if raw == nil {
			return LiveChunk{}, errLiveChunkTooLarge
		}
	}
	for {
		gz, err := gzipMember(raw)
		if err != nil {
			return LiveChunk{}, err
		}
		if len(gz) <= liveMaxChunkGzipBytes {
			return LiveChunk{SessionOffset: sessionOffset, Raw: raw, Gzip: gz, Seq: seq}, nil
		}
		half := cutAtLastNewline(raw[:len(raw)/2])
		if half == nil {
			return LiveChunk{}, errLiveChunkTooLarge
		}
		raw = half
	}
}

// alignLiveStartOffset moves a session start offset back to the start of the line it falls in,
// so the session's first chunk begins with a whole line. The tail-state offset is the file's
// size at the last sync, and the game writes 48 KiB blocks that usually end mid-line.
// Reads at most 64 KiB back. When that window holds no "\n" (a line longer than 64 KiB, never
// seen in a combat log) it returns errLiveNoLineStart: the caller then starts at the next line
// end instead (readChunkAt from offset, then skip to after its first "\n").
func alignLiveStartOffset(src io.ReaderAt, offset int64) (int64, error) {
	if offset <= 0 {
		return 0, nil
	}
	start := max(0, offset-64<<10)
	buf := make([]byte, offset-start)
	n, err := src.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	if n < len(buf) {
		return 0, fmt.Errorf("live chunk: start offset %d is past the end of the file", offset)
	}
	i := bytes.LastIndexByte(buf, '\n')
	if i < 0 {
		if start == 0 {
			return 0, nil // inside the file's first line
		}
		return 0, fmt.Errorf("%w: no line end in the %d bytes before offset %d", errLiveNoLineStart, len(buf), offset)
	}
	return start + int64(i) + 1, nil
}
