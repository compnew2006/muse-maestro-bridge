package main

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestCheckListenLoopbackOnlyByDefault(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8765", "[::1]:8765", "localhost:8765"} {
		if err := checkListen(addr, false); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{"0.0.0.0:8765", "192.168.1.10:8765", ":8765", "example.com:8765"} {
		if err := checkListen(addr, false); err == nil {
			t.Errorf("%s: non-loopback bind accepted without --allow-remote", addr)
		}
		if err := checkListen(addr, true); err != nil {
			t.Errorf("%s with --allow-remote: %v", addr, err)
		}
	}
	if err := checkListen("not-an-address", true); err == nil {
		t.Error("malformed listen address accepted")
	}
}

func TestRunRequiresRole(t *testing.T) {
	var stderr strings.Builder
	code := run(context.Background(), nil, &stderr, func(string) string { return "" })
	if code != 2 || !strings.Contains(stderr.String(), "--role") {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	code = run(context.Background(), []string{"--role", "owner"}, io.Discard, func(string) string { return "" })
	if code != 2 {
		t.Fatalf("unknown role code=%d, want 2", code)
	}
}
