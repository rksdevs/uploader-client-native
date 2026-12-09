package main

import "testing"

func TestIsClientFlush(t *testing.T) {
	cases := map[int64]bool{
		-100:   false, // truncation is not a flush
		0:      false, // no write
		1:      true,
		12_000: true,  // a logout remainder
		49_151: true,  // just under one client write
		49_152: false, // a normal 48 KiB client write
		98_304: false, // two writes merged into one poll
	}
	for growth, want := range cases {
		if got := isClientFlush(growth); got != want {
			t.Errorf("isClientFlush(%d) = %v, want %v", growth, got, want)
		}
	}
}
