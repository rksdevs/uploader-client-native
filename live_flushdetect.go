package main

// Client flush detection (docs/live-logging-spec.md §2 and §5.1a, LL-D16).
//
// The WoW client buffers the combat log and writes it out in blocks of at least 49,152 bytes
// (48 KiB, measured: §2 of the spec). Only on logout or exit does it flush a smaller remainder.
// So a growth step below 48 KiB means the client has written everything it held ("tail
// complete") and the session can finalize with nothing missing.
//
// Heuristic: two writes merged into one poll would hide a flush, so the live loop polls at
// <=250 ms (WP-U2); client writes are seconds apart in raids.
const liveClientWriteMinBytes = 49152

// isClientFlush reports whether one observed growth step is a client flush: more than zero and
// below 49,152 bytes. Zero or negative growth (no write, truncation) is never a flush.
func isClientFlush(growthBytes int64) bool {
	return growthBytes > 0 && growthBytes < liveClientWriteMinBytes
}
