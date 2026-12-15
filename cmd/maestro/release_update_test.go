package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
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

type recordingTransport struct{ name string }

func (r recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Path": {r.name}}, Body: http.NoBody, Request: req}, nil
}

// The proxy decision is per request: a redirect that leaves the
// proxy (NO_PROXY) must go through the guarded direct transport,
// and one that enters it must not.
func TestManifestTransportChoosesPerRequest(t *testing.T) {
	proxy := func(req *http.Request) (*url.URL, error) {
		if req.URL.Hostname() == "direct.example.com" {
			return nil, nil
		}
		if req.URL.Hostname() == "broken.example.com" {
			return nil, fmt.Errorf("bad proxy")
		}
		return url.Parse("http://proxy.local:3128")
	}
	transport := &manifestTransport{proxy: proxy, proxied: recordingTransport{"proxied"}, direct: recordingTransport{"direct"}}
	for host, want := range map[string]string{
		"github.com":         "proxied",
		"direct.example.com": "direct",
	} {
		req, err := http.NewRequest(http.MethodGet, "https://"+host+"/manifest.json", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		if got := resp.Header.Get("X-Path"); got != want {
			t.Fatalf("%s via %s, want %s", host, got, want)
		}
	}
	req, err := http.NewRequest(http.MethodGet, "https://broken.example.com/manifest.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.RoundTrip(req); err == nil {
		t.Fatal("broken proxy config succeeded, want fail-closed error")
	}
}

// Release-asset hosts redirect to a signed download address with
// a query; that hop is allowed, private or credentialed hops are
// not.
func TestCheckManifestRedirect(t *testing.T) {
	for raw, wantErr := range map[string]bool{
		"https://release-assets.githubusercontent.com/asset?sig=abc": false,
		"https://127.0.0.1/manifest.json":                             true,
		"https://user:pass@example.com/manifest.json":                 true,
		"http://example.com/manifest.json":                            true,
	} {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkManifestRedirect(req, nil); (err != nil) != wantErr {
			t.Fatalf("%s err=%v wantErr=%v", raw, err, wantErr)
		}
	}
}
