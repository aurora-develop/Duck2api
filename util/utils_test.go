package util

import (
	"encoding/hex"
	"testing"
)

func TestRandomHexadecimalString(t *testing.T) {
	value := RandomHexadecimalString()
	if _, err := hex.DecodeString(value); err != nil || len(value) != 16 {
		t.Fatalf("invalid message ID suffix %q", value)
	}
}

func TestCountToken(t *testing.T) {
	for input, want := range map[string]int{
		"":                     0,
		"hello world":          2,
		"你好":                   1,
		"supercalifragilistic": 6,
	} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			if got := CountToken(input); got != want {
				t.Fatalf("CountToken(%q) = %d, want %d", input, got, want)
			}
		})
	}
}
