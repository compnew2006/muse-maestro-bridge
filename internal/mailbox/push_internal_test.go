package mailbox

import (
	"testing"
	"time"
)

// Backoff resets only after hello + stability: a relay that
// accepts then drops keeps the backoff growing.
func TestReconnectWaitResetsOnlyAfterStableHello(t *testing.T) {
	cases := []struct {
		name     string
		current  time.Duration
		hello    bool
		lived    time.Duration
		wantWait time.Duration
		wantNext time.Duration
	}{
		{"stable hello resets", 32 * time.Second, true, pushStableAfter, pushBackoffMin, 2 * pushBackoffMin},
		{"long stable resets", pushBackoffMax, true, time.Hour, pushBackoffMin, 2 * pushBackoffMin},
		{"hello then immediate drop keeps growing", 4 * time.Second, true, time.Second, 4 * time.Second, 8 * time.Second},
		{"no hello keeps growing", 4 * time.Second, false, time.Hour, 4 * time.Second, 8 * time.Second},
		{"growth caps at max", pushBackoffMax, false, 0, pushBackoffMax, pushBackoffMax},
		{"first failure doubles from min", pushBackoffMin, false, 0, pushBackoffMin, 2 * pushBackoffMin},
	}
	for _, tc := range cases {
		wait, next := reconnectWait(tc.current, tc.hello, tc.lived)
		if wait != tc.wantWait || next != tc.wantNext {
			t.Errorf("%s: wait=%s next=%s, want wait=%s next=%s",
				tc.name, wait, next, tc.wantWait, tc.wantNext)
		}
	}
}

// First connect emits nothing (startup already announced), a
// flap inside the debounce window emits nothing, and a reconnect
// after the window emits exactly once.
func TestReconnectGateSuppressesFirstAndDebounces(t *testing.T) {
	gate := &reconnectGate{}
	t0 := time.Unix(1_700_000_000, 0)
	if gate.onHello(t0) {
		t.Fatal("first connect emitted a reconnect wake-up")
	}
	if gate.onHello(t0.Add(time.Second)) {
		t.Fatal("flap inside debounce emitted")
	}
	if gate.onHello(t0.Add(reconnectDebounce - time.Second)) {
		t.Fatal("reconnect just inside debounce emitted")
	}
	if !gate.onHello(t0.Add(reconnectDebounce)) {
		t.Fatal("reconnect after debounce suppressed")
	}
	if gate.onHello(t0.Add(reconnectDebounce + time.Second)) {
		t.Fatal("second flap inside new debounce window emitted")
	}
	if !gate.onHello(t0.Add(2 * reconnectDebounce)) {
		t.Fatal("reconnect after second window suppressed")
	}
}
