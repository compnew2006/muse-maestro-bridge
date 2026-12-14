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
// channel (ADR-0014). Reconnected marks a fresh (re)connection —
// mail may have queued while disconnected, so the caller should
// pull its inbox and re-announce. A mail event (Reconnected=false)
// announces newly queued mail. Either way the event is only a
// hint: the durable path stays Inbox + Ack, so a lost or
// duplicated event loses nothing.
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
// reconnect into the same second on recovery.
const (
	pushBackoffMin = time.Second
	pushBackoffMax = time.Minute
)

// Watch subscribes to the relay push channel and blocks until ctx
// is cancelled, reconnecting with backoff. onEvent fires for each
// wake-up (including the initial connect and every reconnect);
// onState reports push connectivity so the caller can choose its
// fallback poll cadence (rare while connected, configured interval
// while not — e.g. a legacy Worker relay answering 404 on /ws).
// Callbacks run on Watch's goroutine and must not block; send to a
// buffered channel. The token travels only in the Authorization
// header and never appears in errors.
func (c *Client) Watch(ctx context.Context, onEvent func(PushEvent), onState func(connected bool)) {
	backoff := pushBackoffMin
	for {
		// Errors surface through onState(false) only; they carry
		// no token and the caller's poll path reports relay trouble.
		_, _ = c.watchOnce(ctx, func(ev PushEvent) {
			if ev.Reconnected {
				backoff = pushBackoffMin
			}
			onEvent(ev)
		}, onState)
		if ctx.Err() != nil {
			return
		}
		onState(false)
		wait := backoff + time.Duration(rand.Int64N(int64(backoff/4)+1))
		if backoff < pushBackoffMax {
			backoff *= 2
			if backoff > pushBackoffMax {
				backoff = pushBackoffMax
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// watchOnce runs one connection until it drops. It reports whether
// the connection ever established (for tests/diagnostics).
func (c *Client) watchOnce(ctx context.Context, onEvent func(PushEvent), onState func(bool)) (bool, error) {
	base, err := CheckBaseURL(c.BaseURL)
	if err != nil {
		return false, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return false, err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return false, fmt.Errorf("mailbox: URL scheme %q, want https", u.Scheme)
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
		return false, ctx.Err()
	case <-timer.C:
		go func() {
			if late := <-dialed; late.conn != nil {
				late.conn.CloseNow()
			}
		}()
		return false, errors.New("mailbox: push dial timed out")
	case result := <-dialed:
		timer.Stop()
		conn, resp, err = result.conn, result.resp, result.err
	}
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return false, ErrAuth
		}
		return false, fmt.Errorf("mailbox: push dial: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)
	onState(true)
	// Fresh connection: mail may have queued while away (or this
	// is the first connect). Wake the caller to pull + re-announce.
	onEvent(PushEvent{Reconnected: true})
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return true, ctx.Err()
			}
			var closeErr websocket.CloseError
			if errors.As(err, &closeErr) && closeErr.Code == websocket.StatusNormalClosure {
				return true, nil
			}
			return true, err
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
		if frame.Type == "mail" {
			onEvent(PushEvent{ID: frame.ID, Sender: frame.Sender, Pending: frame.Pending})
		}
		// "hello" and future frame types need no action: the
		// connect wake-up above already covers catch-up.
	}
}
