// Command bridge-mcp serves the bridge MCP tools
// (send_task, ask_memory, submit_result, review_verdict,
// team_status) for an awake agent, as either the maestro identity
// or one member identity.
//
// MCP is an interface, never the wake mechanism: this process runs
// no poll loop, claims nothing, and wakes nobody. Delivery and
// waking stay with the persistent client daemon (Task 4).
//
// Transports: stdio (local client; the process boundary and the
// 0600 identity file are the gate) or streamable HTTP behind a
// bearer token from BRIDGE_MCP_TOKEN (the Muse custom-connector
// API-key path; token never passes through a flag). HTTP binds
// loopback unless --allow-remote is given explicitly.
//
// Secrets never pass through flags: identities and mailbox tokens
// live in 0600 files outside the repo or in the environment, as
// with the maestro/client binaries.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"muse-maestro-bridge/internal/client"
	"muse-maestro-bridge/internal/maestro"
	bridgemcp "muse-maestro-bridge/internal/mcp"
	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
)

const usage = `usage: bridge-mcp --role maestro|member [flags]

  --role          maestro (send_task/ask_memory/team_status) or
                  member (ask_memory/submit_result/review_verdict/team_status)
  --transport     stdio (default) or http
  --listen        http listen address (default 127.0.0.1:8765)
  --allow-remote  allow a non-loopback http bind (token still required)

maestro: --db/MAESTRO_DB --identity/MAESTRO_IDENTITY
         --mailbox-url/MAESTRO_MAILBOX_URL, token env MAESTRO_MAILBOX_TOKEN
member:  --db/CLIENT_DB --identity/CLIENT_IDENTITY
         --token-file/CLIENT_TOKEN_FILE --mailbox-url/CLIENT_MAILBOX_URL,
         token env CLIENT_MAILBOX_TOKEN
http token: env BRIDGE_MCP_TOKEN (at least 32 bytes)

MCP does not wake anyone; the persistent client daemon does.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stderr, os.Getenv))
}

func run(ctx context.Context, args []string, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("bridge-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	role := fs.String("role", "", "maestro|member")
	transport := fs.String("transport", "stdio", "stdio|http")
	listen := fs.String("listen", "127.0.0.1:8765", "http listen address")
	allowRemote := fs.Bool("allow-remote", false, "allow non-loopback http bind")
	dbPath := fs.String("db", "", "database path (env MAESTRO_DB or CLIENT_DB by role)")
	identityPath := fs.String("identity", "", "identity file (env MAESTRO_IDENTITY or CLIENT_IDENTITY by role)")
	tokenFile := fs.String("token-file", "", "member mailbox token file (env CLIENT_TOKEN_FILE)")
	mailboxURL := fs.String("mailbox-url", "", "mailbox relay base URL (env by role)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected arguments %v\n%s", fs.Args(), usage)
		return 2
	}
	envOr := func(flagVal, envName string) string {
		if flagVal != "" {
			return flagVal
		}
		return getenv(envName)
	}
	logger := slog.New(slog.NewTextHandler(stderr, nil))

	var bridge bridgemcp.Bridge
	var cleanup func()
	var err error
	switch *role {
	case "maestro":
		bridge, cleanup, err = openMaestro(
			envOr(*dbPath, "MAESTRO_DB"),
			envOr(*identityPath, "MAESTRO_IDENTITY"),
			envOr(*mailboxURL, "MAESTRO_MAILBOX_URL"),
			getenv("MAESTRO_MAILBOX_TOKEN"), logger)
	case "member":
		bridge, cleanup, err = openMember(
			envOr(*dbPath, "CLIENT_DB"),
			envOr(*identityPath, "CLIENT_IDENTITY"),
			envOr(*tokenFile, "CLIENT_TOKEN_FILE"),
			envOr(*mailboxURL, "CLIENT_MAILBOX_URL"),
			getenv("CLIENT_MAILBOX_TOKEN"), logger)
	default:
		fmt.Fprintf(stderr, "--role maestro|member is required\n%s", usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer cleanup()

	switch *transport {
	case "stdio":
		server := bridgemcp.NewServer(bridge)
		if err := server.Run(ctx, &sdk.StdioTransport{}); err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		return 0
	case "http":
		if err := checkListen(*listen, *allowRemote); err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 2
		}
		handler, err := bridgemcp.HTTPHandler(bridge, getenv("BRIDGE_MCP_TOKEN"))
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		httpServer := &http.Server{
			Addr: *listen, Handler: handler,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			httpServer.Shutdown(shutdownCtx)
		}()
		logger.Info("bridge-mcp http listening", "addr", *listen, "role", *role)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "unknown --transport %q (stdio|http)\n%s", *transport, usage)
		return 2
	}
}

// checkListen refuses a non-loopback HTTP bind unless the operator
// explicitly allowed it: the bearer token guards the host identity,
// and loopback is the intended Muse connector shape.
func checkListen(addr string, allowRemote bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid --listen %q: %w", addr, err)
	}
	if allowRemote {
		return nil
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--listen %q is not loopback; pass --allow-remote only behind a trusted proxy/tunnel", addr)
	}
	return nil
}

func loadIdentity(path string) (*protocol.Identity, error) {
	if path == "" {
		return nil, fmt.Errorf("--identity (or its env) is required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("identity file %s is group/world accessible (%v); chmod 600 it", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return protocol.ImportIdentity(raw)
}

func openMaestro(dbPath, identityPath, mailboxURL, mailboxToken string, logger *slog.Logger) (bridgemcp.Bridge, func(), error) {
	if dbPath == "" {
		return nil, nil, fmt.Errorf("--db or MAESTRO_DB is required")
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, nil, err
	}
	identity, err := loadIdentity(identityPath)
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	var mailbox *maestro.MailboxClient
	if mailboxURL != "" {
		mailbox = &maestro.MailboxClient{
			BaseURL: mailboxURL, Member: identity.Member(), Token: mailboxToken,
		}
	}
	sink := maestro.AlertSinkFunc(func(_ context.Context, alert store.Alert) error {
		logger.Warn("maestro alert", "kind", alert.Kind, "member", alert.Member, "detail", alert.Detail)
		return nil
	})
	svc, err := maestro.NewService(st, identity, mailbox,
		maestro.Config{Name: identity.Member(), Logger: logger}, sink)
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	return bridgemcp.NewMaestroBridge(svc), func() { st.Close() }, nil
}

func openMember(dbPath, identityPath, tokenFile, mailboxURL, mailboxToken string, logger *slog.Logger) (bridgemcp.Bridge, func(), error) {
	if dbPath == "" || identityPath == "" {
		return nil, nil, fmt.Errorf("--db/CLIENT_DB and --identity/CLIENT_IDENTITY are required")
	}
	opts := client.Options{Token: mailboxToken, Logger: logger}
	if tokenFile != "" {
		opts.TokenPath = tokenFile
	}
	if mailboxURL != "" {
		opts.MailboxURL = mailboxURL
	}
	c, err := client.Open(dbPath, identityPath, opts)
	if err != nil {
		return nil, nil, err
	}
	return bridgemcp.NewMemberBridge(c), func() { c.Close() }, nil
}
