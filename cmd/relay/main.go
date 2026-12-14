// Command relay runs the self-hosted WakilMesh mailbox relay
// (ADR-0014) — the Contabo replacement for the Cloudflare Worker
// mailbox, with the same HTTP contract plus WebSocket push.
//
// Usage:
//
//	relay serve        [-addr 127.0.0.1:8787] [-db path] [-trust-proxy-headers]
//	relay seed-invite  -db path -member NAME [-ttl 24h]
//	relay revoke       -db path -member NAME
//	relay rename       -db path -from OLD -to NEW
//
// serve is the long-running daemon (deploy/wakilmesh-relay.service).
// The operator subcommands open the same SQLite database directly;
// seed-invite prints the one-time invite secret exactly once (only
// its hash is stored) for delivery in that member's install prompt.
// No subcommand prints tokens, and the daemon never logs them.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"wakilmesh/internal/relay"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "relay:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: relay <serve|seed-invite|revoke|rename> [flags]")
	}
	switch args[0] {
	case "serve":
		return cmdServe(args[1:])
	case "seed-invite":
		return cmdSeedInvite(args[1:])
	case "revoke":
		return cmdRevoke(args[1:])
	case "rename":
		return cmdRename(args[1:])
	default:
		return fmt.Errorf("unknown subcommand %q (want serve|seed-invite|revoke|rename)", args[0])
	}
}

func openRelay(dbPath string, trustProxy bool) (*relay.Server, error) {
	if dbPath == "" {
		dbPath = os.Getenv("RELAY_DB")
	}
	if dbPath == "" {
		return nil, fmt.Errorf("-db path or RELAY_DB env is required")
	}
	return relay.Open(relay.Options{DBPath: dbPath, TrustProxyHeaders: trustProxy})
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", envOr("RELAY_ADDR", "127.0.0.1:8787"), "listen address (keep loopback behind the TLS proxy)")
	dbPath := fs.String("db", "", "SQLite database path (or RELAY_DB)")
	trustProxy := fs.Bool("trust-proxy-headers", os.Getenv("RELAY_TRUST_PROXY_HEADERS") == "1",
		"take client IP from X-Real-IP (only behind a proxy that overwrites it)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	srv, err := openRelay(*dbPath, *trustProxy)
	if err != nil {
		return err
	}
	defer srv.Close()

	// Retention on startup, then daily (ADR-0013); the hourly
	// opportunistic pass inside the relay covers the gaps.
	if err := srv.Cleanup(); err != nil {
		slog.Warn("relay startup cleanup", "error", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := srv.Cleanup(); err != nil {
					slog.Warn("relay cleanup", "error", err)
				}
			}
		}
	}()

	httpServer := &http.Server{
		Addr:    *addr,
		Handler: srv.Handler(),
		// No WriteTimeout: WebSocket push connections are
		// long-lived. Header/body reads stay bounded.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.ListenAndServe() }()
	slog.Info("wakilmesh relay serving", "addr", *addr, "trust_proxy_headers", *trustProxy)
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("wakilmesh relay shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Shutdown closes listeners and idle connections; live
		// WebSockets get the grace period, then Close forces it.
		// Queued mail is durable in SQLite either way, and clients
		// reconnect with backoff and re-pull.
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return httpServer.Close()
		}
		return nil
	}
}

func cmdSeedInvite(args []string) error {
	fs := flag.NewFlagSet("seed-invite", flag.ContinueOnError)
	dbPath := fs.String("db", "", "SQLite database path (or RELAY_DB)")
	member := fs.String("member", "", "member name the invite is bound to")
	ttl := fs.Duration("ttl", 24*time.Hour, "invite lifetime")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *member == "" {
		return fmt.Errorf("-member is required")
	}
	srv, err := openRelay(*dbPath, false)
	if err != nil {
		return err
	}
	defer srv.Close()
	secret, err := srv.SeedInvite(*member, *ttl)
	if err != nil {
		return err
	}
	// Printed once for the operator to place in that member's
	// install prompt only. Only the hash is stored.
	fmt.Printf("mailbox invite for %s (one-time, expires in %s):\n%s\n", *member, *ttl, secret)
	return nil
}

func cmdRevoke(args []string) error {
	fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
	dbPath := fs.String("db", "", "SQLite database path (or RELAY_DB)")
	member := fs.String("member", "", "member whose token to revoke")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *member == "" {
		return fmt.Errorf("-member is required")
	}
	srv, err := openRelay(*dbPath, false)
	if err != nil {
		return err
	}
	defer srv.Close()
	if err := srv.RevokeMember(*member); err != nil {
		return err
	}
	fmt.Printf("revoked mailbox token for %s\n", *member)
	return nil
}

func cmdRename(args []string) error {
	fs := flag.NewFlagSet("rename", flag.ContinueOnError)
	dbPath := fs.String("db", "", "SQLite database path (or RELAY_DB)")
	from := fs.String("from", "", "current member name")
	to := fs.String("to", "", "new member name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" || *to == "" {
		return fmt.Errorf("-from and -to are required")
	}
	srv, err := openRelay(*dbPath, false)
	if err != nil {
		return err
	}
	defer srv.Close()
	if err := srv.RenameMember(*from, *to); err != nil {
		return err
	}
	fmt.Printf("renamed relay member %s -> %s (token unchanged)\n", *from, *to)
	return nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
