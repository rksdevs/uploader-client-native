package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// liveTestLog builds n combat-log-like lines with the given line ending.
func liveTestLog(n int, eol string) []byte {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "3/15 20:%02d:%02d.%03d  SPELL_DAMAGE,0x0E000000000%05d,\"Player%d\",0x514,0xF130008F14000%03d,\"Boss\",0xa48,42,\"Spell\",0x1,%d,0,1,0,0,0,nil,nil,nil%s",
			(i/60)%60, i%60, i%1000, i, i%7, i%1000, 1000+i, eol)
	}
	return []byte(b.String())
}

// decodeLikeServer mirrors live_service decodeChunk (cmd/live_service/ingest.go): exactly one
// gzip member, inflating to wantLen bytes, ending in "\n". Kept here so a format drift fails a test.
func decodeLikeServer(body []byte, wantLen int64) ([]byte, string) {
	br := bytes.NewReader(body)
	zr, err := gzip.NewReader(br)
	if err != nil {
		return nil, "BAD_BODY"
	}
	zr.Multistream(false)
	var out bytes.Buffer
	n, err := io.Copy(&out, io.LimitReader(zr, wantLen+1))
	if err != nil {
		return nil, "BAD_BODY"
	}
	if n != wantLen {
		return nil, "LENGTH_MISMATCH"
	}
	if _, err := io.Copy(io.Discard, zr); err != nil {
		return nil, "BAD_BODY"
	}
	if br.Len() != 0 {
		return nil, "BAD_BODY"
	}
	raw := out.Bytes()
	if raw[len(raw)-1] != '\n' {
		return nil, "PARTIAL_LINE"
	}
	return raw, ""
}

func TestCutAtLastNewline(t *testing.T) {
	cases := []struct{ in, want string }{
		{"a\nb\nc", "a\nb\n"},
		{"a\r\nb\r\nc", "a\r\nb\r\n"},
		{"a\r\nb\r", "a\r\n"}, // a CR without its LF is a half line
		{"a\nb\n", "a\nb\n"},
		{"partial", ""},
		{"", ""},
	}
	for _, c := range cases {
		got := cutAtLastNewline([]byte(c.in))
		if string(got) != c.want {
			t.Errorf("cutAtLastNewline(%q) = %q, want %q", c.in, got, c.want)
		}
		if c.want == "" && got != nil {
			t.Errorf("cutAtLastNewline(%q) should be nil", c.in)
		}
	}
}

func TestReadChunkAt_partialLastLine(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		full := liveTestLog(5, eol)
		src := append(append([]byte{}, full...), []byte("3/15 20:00:09.000  SPELL_DA")...)
		got, err := readChunkAt(bytes.NewReader(src), 0, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, full) {
			t.Fatalf("eol %q: got %d bytes, want only the %d bytes of whole lines", eol, len(got), len(full))
		}
		// From the start of the partial line: no whole line yet, no error.
		got, err = readChunkAt(bytes.NewReader(src), int64(len(full)), 1<<20)
		if err != nil || got != nil {
			t.Fatalf("eol %q: partial line alone = %q, %v; want nil, nil", eol, got, err)
		}
		// Offset at EOF: nothing yet, no error.
		if got, err = readChunkAt(bytes.NewReader(full), int64(len(full)), 100); err != nil || got != nil {
			t.Fatalf("at EOF = %q, %v", got, err)
		}
	}
}

func TestReadChunkAt_limitCutsAtLineEnd(t *testing.T) {
	src := liveTestLog(100, "\r\n")
	got, err := readChunkAt(bytes.NewReader(src), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || len(got) > 1000 || !bytes.HasSuffix(got, []byte("\r\n")) || !bytes.HasPrefix(src, got) {
		t.Fatalf("limited read not cut at a CRLF line end: %d bytes", len(got))
	}
}

func TestReadChunkAt_lineLongerThanWindow(t *testing.T) {
	src := []byte(strings.Repeat("x", 500) + "\n")
	if _, err := readChunkAt(bytes.NewReader(src), 0, 100); !errors.Is(err, errLiveLineTooLong) {
		t.Fatalf("err = %v, want errLiveLineTooLong", err)
	}
	if _, err := readChunkAt(bytes.NewReader(src), -1, 100); err == nil {
		t.Fatal("negative offset should fail")
	}
}

// The game writes 48 KiB blocks that end mid-line; streaming them chunk by chunk must deliver
// exactly the source's whole lines, byte for byte, for LF and CRLF files.
func TestReadChunkAt_streamIn48KWritesIsByteExact(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		src := liveTestLog(4000, eol)
		var (
			sent  bytes.Buffer
			acked int64
			seq   int
		)
		for size := int64(0); size < int64(len(src)); {
			size = min(int64(len(src)), size+49152)
			visible := bytes.NewReader(src[:size])
			raw, err := readChunkAt(visible, acked, 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			if raw == nil {
				continue
			}
			seq++
			ch, err := buildChunk(raw, acked, seq)
			if err != nil {
				t.Fatal(err)
			}
			got, code := decodeLikeServer(ch.Gzip, ch.RawLength())
			if code != "" {
				t.Fatalf("server would reject chunk %d: %s", seq, code)
			}
			sent.Write(got)
			acked = ch.EndOffset()
		}
		if !bytes.Equal(sent.Bytes(), src) {
			t.Fatalf("eol %q: streamed %d bytes, source %d; content differs", eol, sent.Len(), len(src))
		}
	}
}

func TestBuildChunk_formatAndHeaders(t *testing.T) {
	raw := liveTestLog(10, "\r\n")
	ch, err := buildChunk(raw, 1234, 7)
	if err != nil {
		t.Fatal(err)
	}
	if got, code := decodeLikeServer(ch.Gzip, int64(len(raw))); code != "" || !bytes.Equal(got, raw) {
		t.Fatalf("decode: code %q", code)
	}
	h := ch.Headers()
	if h["X-Byte-Offset"] != "1234" || h["X-Byte-Length"] != fmt.Sprint(len(raw)) || h["X-Seq"] != "7" {
		t.Fatalf("headers = %v", h)
	}
	if ch.EndOffset() != 1234+int64(len(raw)) {
		t.Fatalf("EndOffset = %d", ch.EndOffset())
	}
	for _, bad := range [][]byte{nil, []byte("no line end"), []byte("a\nb")} {
		if _, err := buildChunk(bad, 0, 1); err == nil {
			t.Errorf("buildChunk(%q) should fail", bad)
		}
	}
	if _, err := buildChunk(raw, -1, 1); err == nil {
		t.Error("negative offset should fail")
	}
}

// Incompressible lines over the 4 MiB gzip cap: the chunk is cut at a line end and still valid.
func TestBuildChunk_overGzipCapIsCutAtLineEnd(t *testing.T) {
	var raw bytes.Buffer
	line := make([]byte, 3000)
	for raw.Len() < 8<<20 { // ~6 bits per byte: about 6 MiB gzip
		_, _ = rand.Read(line)
		for i := range line {
			line[i] = 'A' + line[i]%60 // printable, no "\n", still near-incompressible
			if line[i] == '\n' || line[i] == '\r' {
				line[i] = 'x'
			}
		}
		raw.Write(line)
		raw.WriteByte('\n')
	}
	ch, err := buildChunk(raw.Bytes(), 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.Gzip) > liveMaxChunkGzipBytes {
		t.Fatalf("gzip %d over cap", len(ch.Gzip))
	}
	if len(ch.Raw) >= raw.Len() || !bytes.HasPrefix(raw.Bytes(), ch.Raw) || ch.Raw[len(ch.Raw)-1] != '\n' {
		t.Fatalf("chunk not a whole-line prefix: %d of %d", len(ch.Raw), raw.Len())
	}
	if _, code := decodeLikeServer(ch.Gzip, ch.RawLength()); code != "" {
		t.Fatalf("server would reject: %s", code)
	}
}

func TestAlignLiveStartOffset(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		src := liveTestLog(5, eol)
		lineLen := int64(bytes.IndexByte(src, '\n') + 1)
		r := bytes.NewReader(src)
		cases := []struct{ in, want int64 }{
			{0, 0},
			{lineLen, lineLen},       // already at a line start
			{lineLen + 5, lineLen},   // mid-line goes back
			{2*lineLen - 1, lineLen}, // just before "\n"
			{int64(len(src)), int64(len(src))},
		}
		for _, c := range cases {
			got, err := alignLiveStartOffset(r, c.in)
			if err != nil || got != c.want {
				t.Errorf("eol %q align(%d) = %d, %v; want %d", eol, c.in, got, err, c.want)
			}
		}
		if _, err := alignLiveStartOffset(r, int64(len(src))+1); err == nil {
			t.Error("offset past EOF should fail")
		}
	}
}

// sizedReaderAt records the buffer sizes ReadAt is asked for.
type sizedReaderAt struct {
	*bytes.Reader
	asked []int
}

func (s *sizedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	s.asked = append(s.asked, len(p))
	return s.Reader.ReadAt(p, off)
}

// A 4 MiB limit on a poll that finds a few KiB must not allocate 4 MiB.
func TestReadChunkAt_limitLargerThanAvailableReadsOnlyAvailable(t *testing.T) {
	src := liveTestLog(50, "\n")
	off := int64(bytes.IndexByte(src, '\n') + 1)
	r := &sizedReaderAt{Reader: bytes.NewReader(src)}
	got, err := readChunkAt(r, off, liveDefaultBatchRawBytes)
	if err != nil || !bytes.Equal(got, src[off:]) {
		t.Fatalf("got %d bytes, %v", len(got), err)
	}
	if len(r.asked) != 1 || int64(r.asked[0]) != int64(len(src))-off {
		t.Fatalf("ReadAt asked for %v bytes, want %d", r.asked, int64(len(src))-off)
	}

	// *os.File: size from Stat.
	path := filepath.Join(t.TempDir(), combatLogFileName)
	if err := os.WriteFile(path, src, 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := readChunkAt(f, off, liveDefaultBatchRawBytes); err != nil || !bytes.Equal(got, src[off:]) {
		t.Fatalf("os.File: %d bytes, %v", len(got), err)
	}
	if size, ok, err := liveSourceSize(f); !ok || err != nil || size != int64(len(src)) {
		t.Fatalf("liveSourceSize(os.File) = %d %v %v", size, ok, err)
	}
}

// The file shrank under the session: a distinct error, not "nothing new".
func TestReadChunkAt_offsetPastEndIsTruncation(t *testing.T) {
	src := liveTestLog(10, "\r\n")
	_, err := readChunkAt(bytes.NewReader(src), int64(len(src))+1, 1<<20)
	if !errors.Is(err, errLiveSourceTruncated) {
		t.Fatalf("err = %v, want errLiveSourceTruncated", err)
	}
	path := filepath.Join(t.TempDir(), combatLogFileName)
	if err := os.WriteFile(path, src[:100], 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := readChunkAt(f, int64(len(src)), 1<<20); !errors.Is(err, errLiveSourceTruncated) {
		t.Fatalf("os.File: err = %v", err)
	}
}

func TestAlignLiveStartOffset_lineLongerThanWindow(t *testing.T) {
	head := []byte("3/15 20:00:00.000  SPELL_DAMAGE,a\n")
	long := append(append([]byte{}, head...), bytes.Repeat([]byte("x"), 70<<10)...)
	long = append(long, '\n')
	// Offset deep inside the 70 KiB line: no "\n" in the 64 KiB before it.
	off := int64(len(head)) + 68<<10
	if _, err := alignLiveStartOffset(bytes.NewReader(long), off); !errors.Is(err, errLiveNoLineStart) {
		t.Fatalf("err = %v, want errLiveNoLineStart", err)
	}
	// Inside the first line of the file (no "\n" before, window reaches byte 0): offset 0.
	if got, err := alignLiveStartOffset(bytes.NewReader(long), 10); err != nil || got != 0 {
		t.Fatalf("first line: %d %v", got, err)
	}
}

// Session starting mid-file (old content before it, start not at 0): the stream must carry
// session offsets (0-based) in X-Byte-Offset while reading SOURCE offsets, and still reproduce
// the source from the session start byte for byte. Resumes from a saved state halfway through.
func TestLiveStream_nonZeroStartUsesSessionOffsets(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		old := liveTestLog(700, eol)
		src := append(append([]byte{}, old...), liveTestLog(3000, eol)...)
		start, err := alignLiveStartOffset(bytes.NewReader(src), int64(len(old))-37) // mid-line baseline
		if err != nil {
			t.Fatal(err)
		}
		if start == 0 || start >= int64(len(old)) {
			t.Fatalf("aligned start %d", start)
		}
		st := LiveState{SessionID: "s", StartOffset: start}
		var (
			server  bytes.Buffer // what the server stores, session byte 0 first
			seq     int
			resumed bool
		)
		for size := start; size < int64(len(src)); {
			size = min(int64(len(src)), size+49152)
			visible := bytes.NewReader(src[:size])
			raw, err := readChunkAt(visible, st.SourcePoint(), 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			if raw == nil {
				continue
			}
			seq++
			ch, err := buildChunk(raw, st.AckedOffset, seq)
			if err != nil {
				t.Fatal(err)
			}
			// Server side: offset must equal what it holds (live_service offsetVerdict).
			if ch.SessionOffset != int64(server.Len()) {
				t.Fatalf("eol %q chunk %d: X-Byte-Offset %d, server holds %d", eol, seq, ch.SessionOffset, server.Len())
			}
			got, code := decodeLikeServer(ch.Gzip, ch.RawLength())
			if code != "" {
				t.Fatalf("server would reject: %s", code)
			}
			server.Write(got)
			if err := st.recordLiveAck(visible, ch.EndOffset()); err != nil {
				t.Fatal(err)
			}
			if !resumed && server.Len() > len(src)/3 {
				// Restart: save, load, resume against the file as it is now.
				path := filepath.Join(t.TempDir(), liveStateFileName)
				if err := saveLiveStateFile(path, st); err != nil {
					t.Fatal(err)
				}
				loaded, _, err := loadLiveStateFile(path)
				if err != nil {
					t.Fatal(err)
				}
				d, err := decideLiveResume(loaded, "ACTIVE", int64(server.Len()), visible)
				if err != nil || d.Action != LiveResumeContinue || d.SourceOffset != start+int64(server.Len()) {
					t.Fatalf("resume: %+v %v", d, err)
				}
				st = loaded
				resumed = true
			}
		}
		if !resumed || !bytes.Equal(server.Bytes(), src[start:]) {
			t.Fatalf("eol %q: server holds %d bytes, want source from %d (%d bytes)", eol, server.Len(), start, len(src)-int(start))
		}
	}
}
