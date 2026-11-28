package main

import (
	"encoding/hex"
	"testing"
)

func TestEnsureContentKeyCreatesAndReusesKey(t *testing.T) {
	sec := Secrets{}

	first, created := ensureContentKey(&sec, "revamp", "6.0.0-beta")
	if !created {
		t.Fatal("expected a new content key")
	}
	key, err := hex.DecodeString(first.Key)
	if err != nil || len(key) != 32 {
		t.Fatalf("expected a 32-byte key, got %q", first.Key)
	}
	iv, err := hex.DecodeString(first.IV)
	if err != nil || len(iv) != 16 {
		t.Fatalf("expected a 16-byte IV, got %q", first.IV)
	}

	second, created := ensureContentKey(&sec, "revamp", "6.0.0-beta")
	if created {
		t.Fatal("expected the existing content key to be reused")
	}
	if second != first {
		t.Fatal("content key changed when reused")
	}
}
