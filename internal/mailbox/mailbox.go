// Package mailbox is the shared transport client for the
// owner-owned Cloudflare Worker relay (ADR-0005), used by both the
// maestro service and the member client so the two sides cannot
// drift apart. The relay queues and forwards; it decides nothing.
// Bodies are encoded protocol envelopes, sealed to the recipient,
// so the relay sees metadata and ciphertext only.
package mailbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"muse-maestro-bridge/internal/protocol"
)

// Transport errors. Callers classify permanent failures
// (ErrConflict, ErrTooLarge, ErrInvalidShape) as terminal and
// everything else as transient relay trouble worth retrying.
var (
	ErrAuth     = errors.New("mailbox: authentication failed")
	ErrConflict = errors.New("mailbox: message id conflict")
	ErrTooLarge = errors.New("mailbox: envelope exceeds mailbox body limit")
	// ErrInvalidShape is a permanent shape failure: the
	// message ID or recipient name can never fit the mailbox shape,
	// so retrying is pointless. Callers must treat it like
	// ErrTooLarge/ErrConflict (terminal), never as a
	// transient relay failure.
	ErrInvalidShape = errors.New("mailbox: message shape invalid")
)

// MaxBody mirrors the Worker relay's body cap. Envelopes larger
// than this fail terminally with a visible error; chunking belongs
// to file transfer (Task 10).
const MaxBody = 65536

// mailboxIDRE is the Worker's message ID shape. Member names use
// protocol.ValidMemberName, which is the same shape the Worker
// enforces for members, enforced at identity/invite/register time
// so an undeliverable name cannot enter the roster.
var mailboxIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidMessageID reports whether id fits the relay's message ID
// shape. Envelope IDs keep the wider protocol shape, so senders
// hash them into this shape (see the maestro/client mailbox ID
// derivation) instead of embedding them raw.
func ValidMessageID(id string) bool { return mailboxIDRE.MatchString(id) }

// Client talks to the Worker mailbox as one member. Token is
// the member's mailbox credential: it lives outside the repo and
// the database (environment or 0600 file), is sent only as a bearer
// header to the mailbox, and never appears in errors or logs.
type Client struct {
	BaseURL string
	Member  string
	Token   string
	HTTP    *http.Client
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// CheckBaseURL validates a mailbox base URL and returns it without
// a trailing slash. It refuses plaintext HTTP to non-loopback
// hosts: the bearer token and envelope metadata must travel over
// TLS.
func CheckBaseURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("mailbox: invalid mailbox URL %q", base)
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("mailbox: URL must be https (got http for %s)", host)
		}
	} else if u.Scheme != "https" {
		return "", fmt.Errorf("mailbox: URL scheme %q, want https", u.Scheme)
	}
	return strings.TrimRight(base, "/"), nil
}

func (c *Client) do(ctx context.Context, method, path string, payload any, out any) (int, error) {
	base, err := CheckBaseURL(c.BaseURL)
	if err != nil {
		return 0, err
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, fmt.Errorf("mailbox: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20)) // inbox: 100 messages x 64KiB bodies
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return resp.StatusCode, ErrAuth
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(raw))
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return resp.StatusCode, fmt.Errorf("mailbox: %s %s: status %d: %s",
			method, path, resp.StatusCode, detail)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("mailbox: %s %s: decode: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// Join redeems a one-time mailbox invite for a member token.
// The returned token is a secret: persist it outside the repo with
// 0600 permissions, never log it.
func Join(ctx context.Context, baseURL, member, invite string, httpClient *http.Client) (string, error) {
	if !protocol.ValidMemberName(member) {
		return "", fmt.Errorf("%w: invalid mailbox member name %q", ErrInvalidShape, member)
	}
	client := &Client{BaseURL: baseURL, Member: member, HTTP: httpClient}
	var out struct {
		Member string `json:"member"`
		Token  string `json:"token"`
	}
	_, err := client.do(ctx, http.MethodPost, "/join",
		map[string]string{"member": member, "invite": invite}, &out)
	if err != nil {
		return "", err
	}
	if out.Token == "" || out.Member != member {
		return "", errors.New("mailbox: join returned no token")
	}
	return out.Token, nil
}

// Health checks the mailbox relay is reachable.
func (c *Client) Health(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodGet, "/healthz", nil, nil)
	return err
}

// Send queues one message body for a recipient. duplicate reports
// the mailbox already held this exact message (safe redelivery).
// A conflicting body under the same ID is ErrConflict.
func (c *Client) Send(ctx context.Context, id, to, body string) (duplicate bool, err error) {
	if !mailboxIDRE.MatchString(id) {
		return false, fmt.Errorf("%w: invalid mailbox message id %q", ErrInvalidShape, id)
	}
	if !protocol.ValidMemberName(to) {
		return false, fmt.Errorf("%w: invalid mailbox recipient %q", ErrInvalidShape, to)
	}
	if len(body) > MaxBody {
		return false, fmt.Errorf("%w: %d bytes > %d", ErrTooLarge, len(body), MaxBody)
	}
	var out struct {
		Queued    bool `json:"queued"`
		Duplicate bool `json:"duplicate"`
	}
	status, err := c.do(ctx, http.MethodPost, "/send",
		map[string]string{"id": id, "to": to, "body": body}, &out)
	if status == http.StatusConflict {
		return false, ErrConflict
	}
	if err != nil {
		return false, err
	}
	return out.Duplicate, nil
}

// Message is one unacknowledged mailbox message.
type Message struct {
	ID        string    `json:"id"`
	Sender    string    `json:"sender"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// Inbox pulls unacknowledged messages for this member, oldest
// first (the relay caps a page at 100). Messages stay until Ack; a
// crash before Ack redelivers, and envelope dedup at the receiver
// absorbs the repeat.
func (c *Client) Inbox(ctx context.Context) ([]Message, error) {
	var out struct {
		Member   string    `json:"member"`
		Messages []Message `json:"messages"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/inbox", nil, &out); err != nil {
		return nil, err
	}
	return out.Messages, nil
}

// Ack acknowledges one mailbox message. Idempotent at the relay.
func (c *Client) Ack(ctx context.Context, id string) error {
	if !mailboxIDRE.MatchString(id) {
		return fmt.Errorf("%w: invalid mailbox message id %q", ErrInvalidShape, id)
	}
	_, err := c.do(ctx, http.MethodPost, "/ack", map[string]string{"id": id}, nil)
	return err
}
