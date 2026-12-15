package main

import (
	"context"
	"testing"
	"time"
)

// The manifest fetch dialer refuses local targets before any
// connection, including 0.0.0.0/8 forms that reach loopback.
func TestPublicDialContextRefusesLocal(t *testing.T) {
	for _, addr := range []string{"localhost:443", "127.0.0.1:443", "0.0.0.1:443"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := publicDialContext(ctx, "tcp", addr)
		cancel()
		if err == nil {
			conn.Close()
			t.Fatalf("dial %s succeeded, want refusal", addr)
		}
	}
}
