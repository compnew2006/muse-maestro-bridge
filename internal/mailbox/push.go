package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// PushEvent is one wake-up from the relay's WebSocket push
// channel (ADR-0014). Reconnected marks a re-established
// connection after a drop — mail may have queued while
// disconnected, so the caller should pull its inbox and
// re-announce. The FIRST connection emits no Reconnected event:
// callers announce and pull on startup already, so a first-connect
// wake-up would only duplicate that announce. Reconnect wake-ups
// are also debounced (see reconnectDebounce) so a flapping relay
// cannot drive an announce storm; a pending-mail hint still
// wakes the caller for actual mail. A mail event
// (Reconnected=false) announces newly queued mail. Either way the
// event is only a hint: the durable path stays Inbox + Ack, so a
// lost or duplicated event loses nothing.
type PushEvent struct {
	Reconnected bool
	ID          string // message id, when the relay named it
	Sender      string
	Pending     int // unacked count hinted on connect
}

// PushFallbackInterval is the rare safety poll cadence while push
// is connected: even if every push frame were lost, mail still
// lands within this bound. Fast periodic polling is gone; against
// a legacy relay without /ws the caller's configured poll interval
// still applies (see Watch state callback).
const PushFallbackInterval = time.Minute

// pushBackoff bounds reconnect attempts: 1s doubling to 60s with
// jitter, so a relay outage does not synchronize every member's
// reconnect into the same second on recovery. The backoff resets
// only after a connection proves stable — hello received AND
// pushStableAfter elapsed on that connection. A relay that
// accepts the upgrade then drops it (hello or not) keeps the
// backoff growing instead of resetting it every flap.
const (
	pushBackoffMin  = time.Second
	pushBackoffMax  = time.Minute
	pushStableAfter = 30 * time.Second
	// reconnectDebounce is the minimum spacing between emitted
	// Reconnected wake-ups (the first connection counts as the
	// start of the window). Mail hints are never debounced.
	reconnectDebounce = 30 * time.Second
)

// reconnectWait decides the delay before the next dial and the
// backoff to carry forward, given how the last connection ended.
// Only a stable connection (hello + pushStableAfter) earns the
// minimum delay again.
func reconnectWait(current time.Duration, hello bool, lived time.Duration) (wait, next time.Duration) {
	wait = current
	if hello && lived >= pushStableAfter {
		wait = pushBackoffMin
	}
	next = wait * 2
	if next > pushBackoffMax {
		next = pushBackoffMax
	}
	return wait, next
}

// reconnectGate decides whether a hello emits a Reconnected
// wake-up: never for the first connection (startup already
// announced + pulled), and at most once per reconnectDebounce
// after that, so relay flapping cannot storm re-announces.
type reconnectGate struct {
	seenHello bool
	lastEmit  time.Time
}

func (g *reconnectGate) onHello(now time.Time) bool {
	if !g.seenHello {
		g.seenHello = true
		g.lastEmit = now
		return false
	}
	if now.Sub(g.lastEmit) < reconnectDebounce {
		return false
	}
	g.lastEmit = now
	return true
}

// Watch subscribes to the relay push channel and blocks until ctx
// is cancelled, reconnecting with backoff. onEvent fires for mail
// wake-ups and for debounced reconnect wake-ups (never for the
// first connection — startup already announced and pulled);
// onState reports push connectivity (true only after the relay
// hello) so the caller can choose its
// fallback poll cadence (rare while connected, configured interval
// while not — e.g. a legacy Worker relay answering 404 on /ws).
// Callbacks run on Watch's goroutine and must not block; send to a
// buffered channel. The token travels only in the Authorization
// header and never appears in errors.
func (c *Client) Watch(ctx context.Context, onEvent func(PushEvent), onState func(connected bool)) {
	backoff := pushBackoffMin
	gate := &reconnectGate{}
	for {
		// Errors surface through onState(false) only; they carry
		// no token and the caller's poll path reports relay trouble.
		hello, lived, _ := c.watchOnce(ctx, gate, onEvent, onState)
		if ctx.Err() != nil {
			return
		}
		onState(false)
		var wait time.Duration
		wait, backoff = reconnectWait(backoff, hello, lived)
		wait += time.Duration(rand.Int64N(int64(wait/4) + 1))
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// watchOnce runs one connection until it drops. It reports
// whether the relay hello arrived and how long the connection
// lived after it, so Watch can tell a stable connection from a
// flap. Connected state and the (gated) Reconnected wake-up fire
// on hello, not on dial: an upgrade the relay immediately drops
// never reports connected.
func (c *Client) watchOnce(ctx context.Context, gate *reconnectGate, onEvent func(PushEvent), onState func(bool)) (hello bool, lived time.Duration, err error) {
	base, err := CheckBaseURL(c.BaseURL)
	if err != nil {
		return false, 0, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return false, 0, err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return false, 0, fmt.Errorf("mailbox: URL scheme %q, want https", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws"

	header := http.Header{}
	if c.Token != "" {
		header.Set("Authorization", "Bearer "+c.Token)
	}
	// The shared HTTP client carries a 30s timeout for request/
	// response calls; on an upgraded WebSocket that deadline would
	// kill the long-lived connection. Clone without the timeout,
	// keeping transport and jar (tests, proxies).
	httpClient := c.httpClient()
	clone := *httpClient
	clone.Timeout = 0
	// Handshake timeout without a cancellable dial context:
	// cancelling the context that created an upgraded connection
	// can kill the live socket, and a WithTimeout context would
	// do it 30s in. Race the dial against a timer instead; a late
	// connection is closed on arrival.
	type dialResult struct {
		conn *websocket.Conn
		resp *http.Response
		err  error
	}
	dialed := make(chan dialResult, 1)
	go func() {
		conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{
			HTTPClient: &clone,
			HTTPHeader: header,
		})
		dialed <- dialResult{conn, resp, err}
	}()
	var conn *websocket.Conn
	var resp *http.Response
	timer := time.NewTimer(30 * time.Second)
	select {
	case <-ctx.Done():
		timer.Stop()
		go func() {
			if late := <-dialed; late.conn != nil {
				late.conn.CloseNow()
			}
		}()
		return false, 0, ctx.Err()
	case <-timer.C:
		go func() {
			if late := <-dialed; late.conn != nil {
				late.conn.CloseNow()
			}
		}()
		return false, 0, errors.New("mailbox: push dial timed out")
	case result := <-dialed:
		timer.Stop()
		conn, resp, err = result.conn, result.resp, result.err
	}
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return false, 0, ErrAuth
		}
		return false, 0, fmt.Errorf("mailbox: push dial: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)
	var helloAt time.Time
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			if !helloAt.IsZero() {
				lived = time.Since(helloAt)
			}
			if ctx.Err() != nil {
				return hello, lived, ctx.Err()
			}
			var closeErr websocket.CloseError
			if errors.As(err, &closeErr) && closeErr.Code == websocket.StatusNormalClosure {
				return hello, lived, nil
			}
			return hello, lived, err
		}
		var frame struct {
			Type    string `json:"type"`
			ID      string `json:"id"`
			Sender  string `json:"sender"`
			Pending int    `json:"pending"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			continue // unknown frame: ignore, never fatal
		}
		if !hello {
			// First frame (hello by contract; any valid frame
			// proves the relay side is really serving push):
			// report connected, and wake for catch-up only when
			// the gate allows — not on first connect, not inside
			// the debounce window. The pending-mail hint that
			// follows still wakes the caller for queued mail.
			hello = true
			helloAt = time.Now()
			onState(true)
			if gate.onHello(helloAt) {
				onEvent(PushEvent{Reconnected: true})
			}
		}
		if frame.Type == "mail" {
			onEvent(PushEvent{ID: frame.ID, Sender: frame.Sender, Pending: frame.Pending})
		}
	}
}
