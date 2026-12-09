package main

import (
	"net/http"
	"testing"
	"time"
)

// fixedRand makes the jitter factor 1 - 0.2 + 0.4*v.
func fixedRand(v float64) func() float64 { return func() float64 { return v } }

func TestLiveBackoff_doublesToCapAndResets(t *testing.T) {
	b := newLiveBackoff()
	b.rand = fixedRand(0.5) // no jitter
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	for i, w := range want {
		if got := b.Next(0); got != w*time.Second {
			t.Fatalf("step %d = %v, want %v", i, got, w*time.Second)
		}
	}
	b.Reset()
	if got := b.Next(0); got != time.Second {
		t.Fatalf("after reset = %v", got)
	}
}

func TestLiveBackoff_jitterWithin20Percent(t *testing.T) {
	low, high := newLiveBackoff(), newLiveBackoff()
	low.rand, high.rand = fixedRand(0), fixedRand(0.999999)
	for i := 0; i < 8; i++ {
		lo, hi := low.Next(0), high.Next(0)
		base := min(time.Second<<i, 30*time.Second)
		if lo != time.Duration(float64(base)*0.8) {
			t.Fatalf("step %d low = %v, want %v", i, lo, time.Duration(float64(base)*0.8))
		}
		if hi <= base || hi > time.Duration(float64(base)*1.2) {
			t.Fatalf("step %d high = %v, base %v", i, hi, base)
		}
	}
	// The real source stays inside the band too.
	b := newLiveBackoff()
	for i := 0; i < 100; i++ {
		if got := b.Next(0); got < 800*time.Millisecond || got > 36*time.Second {
			t.Fatalf("wait %v outside ±20%% of 1 s..30 s", got)
		}
	}
}

func TestLiveBackoff_retryAfterWinsWhenLonger(t *testing.T) {
	b := newLiveBackoff()
	b.rand = fixedRand(0.5)
	if got := b.Next(5 * time.Second); got != 5*time.Second {
		t.Fatalf("Retry-After 5s = %v", got)
	}
	// The backoff still advanced (2 s now), and a shorter Retry-After does not shorten it.
	if got := b.Next(time.Second); got != 2*time.Second {
		t.Fatalf("shorter Retry-After = %v", got)
	}
	if got := b.Next(2 * time.Minute); got != 2*time.Minute {
		t.Fatalf("long Retry-After = %v", got)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"":                     0,
		"5":                    5 * time.Second,
		" 2 ":                  2 * time.Second,
		"0":                    0,
		"-3":                   0,
		"soon":                 0,
		"600":                  10 * time.Minute,
		"601":                  10 * time.Minute,
		"99999999999999999999": 0, // overflows int64: not a number
		"86400":                10 * time.Minute,
		now.Add(10 * time.Second).Format(http.TimeFormat): 10 * time.Second,
		now.Add(-time.Minute).Format(http.TimeFormat):     0,
		now.Add(3 * time.Hour).Format(http.TimeFormat):    10 * time.Minute,
	}
	for in, want := range cases {
		if got := parseRetryAfter(in, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}
