package main

import (
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// liveBackoff is the live session's retry wait (docs/live-logging-spec.md §5.1a #1): 1 s,
// doubling to 30 s; a server Retry-After wins when it is longer. Mirrors the reference client
// in the server repo (cmd/live_replay/faults.go Backoff), plus ±20% jitter so many uploaders cut
// off by the same outage don't all retry in the same second. Not safe for concurrent use: one
// per session loop.
type liveBackoff struct {
	min, max time.Duration
	cur      time.Duration
	// rand returns a value in [0,1); injected by tests so waits are deterministic.
	rand func() float64
}

const (
	liveBackoffMin    = time.Second
	liveBackoffMax    = 30 * time.Second
	liveBackoffJitter = 0.2
	// liveRetryAfterMax caps a server Retry-After, so a bad header can't park the session.
	liveRetryAfterMax = 10 * time.Minute
)

func newLiveBackoff() *liveBackoff {
	return &liveBackoff{min: liveBackoffMin, max: liveBackoffMax, rand: rand.Float64}
}

// Next returns the wait before the next retry and moves the backoff one step. The step (1 s,
// 2 s, … 30 s) gets ±20% jitter; a longer Retry-After is used as is.
func (b *liveBackoff) Next(retryAfter time.Duration) time.Duration {
	if b.cur == 0 {
		b.cur = b.min
	} else if b.cur *= 2; b.cur > b.max {
		b.cur = b.max
	}
	wait := b.cur
	if b.rand != nil {
		factor := 1 - liveBackoffJitter + 2*liveBackoffJitter*b.rand()
		wait = time.Duration(float64(b.cur) * factor)
	}
	if retryAfter > wait {
		return retryAfter
	}
	return wait
}

// Reset is called after a success.
func (b *liveBackoff) Reset() { b.cur = 0 }

// parseRetryAfter reads a Retry-After header: delay seconds or an HTTP date (now is used for the
// date form). Missing, invalid or past values give 0; values are capped at liveRetryAfterMax.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var d time.Duration
	if s, err := strconv.ParseInt(value, 10, 64); err == nil {
		if s <= 0 {
			return 0
		}
		if s > int64(liveRetryAfterMax/time.Second) {
			return liveRetryAfterMax
		}
		d = time.Duration(s) * time.Second
	} else if t, err := http.ParseTime(value); err == nil {
		d = t.Sub(now)
	}
	if d <= 0 {
		return 0
	}
	return min(d, liveRetryAfterMax)
}
