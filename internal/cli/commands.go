package cli

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/docs"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/scenario"
	"github.com/arran4/records/internal/skill"
	"github.com/arran4/records/internal/version"
	"github.com/arran4/records/internal/web"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func loadConfig(dataDirOverride string) AppConfig {
	return LoadConfig(dataDirOverride, os.Getenv)
}

func (cfg AppConfig) openRecords(ctx context.Context) (*records.Records, error) {
	return records.Open(ctx, records.OpenOptions{
		DatabasePath: cfg.DBPath, BlobsPath: cfg.BlobsDir, MaxUploadBytes: cfg.MaxUploadMB << 20,
		Config: records.Config{
			LeaseDuration: time.Duration(cfg.LeaseMinutes) * time.Minute,
			PublicURL:     cfg.PublicURL,
		},
	})
}

// Serve is a subcommand `records serve` -- Start the Records HTTP, REST, MCP, and embedded web UI server.
//
// Flags:
//
//	dataDir:       --data-dir        Persistent data directory
//	listen:        --listen          HTTP listen address (default from RECORDS_LISTEN or :8080)
//	publicURL:     --public-url      Explicit public HTTPS base URL for OAuth 2.1 discovery (or RECORDS_PUBLIC_URL)
//	oauthAllowDCR: --oauth-allow-dcr Enable opt-in RFC 7591 dynamic client registration (or RECORDS_OAUTH_ALLOW_DCR)
//	logLevel:      --log-level       Log level: debug, info, warn, or error (default from RECORDS_LOG_LEVEL or info)
func Serve(dataDir string, listen string, publicURL string, oauthAllowDCR bool, logLevel string) error {
	cfg := loadConfig(dataDir)
	if strings.TrimSpace(listen) != "" {
		cfg.Listen = strings.TrimSpace(listen)
	}
	if strings.TrimSpace(publicURL) != "" {
		cfg.PublicURL = strings.TrimSpace(publicURL)
	}
	if oauthAllowDCR {
		cfg.OAuthAllowDCR = true
	}
	if strings.TrimSpace(logLevel) != "" {
		cfg.LogLevel = strings.ToLower(strings.TrimSpace(logLevel))
	}
	logger, err := NewLogger(os.Stderr, cfg.LogLevel)
	if err != nil {
		return err
	}
	slog.SetDefault(logger)

	validatedPublicURL, err := records.ValidatePublicURL(cfg.PublicURL)
	if err != nil {
		return err
	}
	cfg.PublicURL = validatedPublicURL

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	apiSrv := api.NewServer(svc, api.ServerConfig{
		MaxUploadBytes:   cfg.MaxUploadMB << 20,
		CookieSecure:     cfg.CookieSecure,
		PublicURL:        cfg.PublicURL,
		OAuthAllowDCR:    cfg.OAuthAllowDCR,
		OAuthDiagnostics: cfg.OAuthDiagnostics,
		Logger:           logger,
		OpenAPISpec:      docs.OpenAPISpec,
		MCPHandler:       mcpserver.NewHTTPHandler(svc),
		WebHandler:       web.NewAppHandler(svc, web.Config{CookieSecure: cfg.CookieSecure, PublicURL: cfg.PublicURL, OAuthAllowDCR: cfg.OAuthAllowDCR, MaxUploadBytes: cfg.MaxUploadMB << 20}),
	})

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           apiSrv,
		ReadHeaderTimeout: 15 * time.Second,
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}

	oauthEnabled := cfg.PublicURL != ""
	startupAttrs := []any{
		"version", version.String(),
		"commit", version.Commit(),
		"build_date", version.Date(),
		"listen", ln.Addr().String(),
		"data_dir", cfg.DataDir,
		"instance_id", svc.InstanceID(),
		"migrations_ready", true,
		"log_level", cfg.LogLevel,
		"oauth_enabled", oauthEnabled,
		"oauth_dcr_enabled", oauthEnabled && cfg.OAuthAllowDCR,
		"oauth_diagnostics_enabled", cfg.OAuthDiagnostics,
	}
	if oauthEnabled {
		startupAttrs = append(startupAttrs, "public_url", cfg.PublicURL)
	}
	logger.Info("records server starting", startupAttrs...)
	if !oauthEnabled {
		logger.Warn("OAuth 2.1 discovery and remote MCP authorization are disabled because RECORDS_PUBLIC_URL is unset")
	}

	return serveListener(ctx, ln, httpSrv, 10*time.Second)
}

func serveListener(ctx context.Context, ln net.Listener, srv *http.Server, shutdownTimeout time.Duration) error {
	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return srv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
}

// Migrate is a subcommand `records migrate` -- Apply embedded Goose SQLite database migrations.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
func Migrate(dataDir string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	sqlDB, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	inst, _ := db.InstanceID(ctx, sqlDB)
	fmt.Printf("migrations applied cleanly (instance_id=%s, db=%s)\n", inst, cfg.DBPath)
	return nil
}

// Bootstrap is a subcommand `records bootstrap` -- Create the initial admin account, self-contact, and Personal group.
//
// Flags:
//
//	dataDir:  --data-dir Persistent data directory
//	email:    --email    Admin email address (required)
//	name:     --name     Admin display name (required)
//	password: --password Admin password (or set RECORDS_BOOTSTRAP_PASSWORD)
func Bootstrap(dataDir string, email string, name string, password string) error {
	pw := password
	if pw == "" {
		pw = os.Getenv("RECORDS_BOOTSTRAP_PASSWORD")
	}
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       email,
		DisplayName: name,
		Password:    pw,
	})
	if err != nil {
		return err
	}
	fmt.Printf("bootstrapped admin account id=%s email=%s\n", acc.ID, acc.Email)
	return nil
}

// UserCmd is a command `records user` -- Manage local user accounts.
type UserCmd struct{}

// UserCreate is a subcommand `records user create` -- Create a new local user account.
//
// Flags:
//
//	dataDir:  --data-dir Persistent data directory
//	email:    --email    User email address (required)
//	name:     --name     User display name (required)
//	password: --password User password (or set RECORDS_USER_PASSWORD)
//	isAdmin:  --admin    Grant admin privileges
func UserCreate(dataDir string, email string, name string, password string, isAdmin bool) error {
	pw := password
	if pw == "" {
		pw = os.Getenv("RECORDS_USER_PASSWORD")
	}
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	acc, err := svc.CreateUser(ctx, nil, records.BootstrapInput{
		Email:       email,
		DisplayName: name,
		Password:    pw,
	}, isAdmin)
	if err != nil {
		return err
	}
	fmt.Printf("created user id=%s email=%s admin=%v\n", acc.ID, acc.Email, acc.IsAdmin)
	return nil
}

// TokenCmd is a command `records token` -- Manage scoped agent Bearer tokens.
type TokenCmd struct{}

func splitCSV(value string) []string {
	if value == "" {
		return nil
	}
	parts := make([]string, 0)
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			parts = append(parts, item)
		}
	}
	return parts
}

// TokenCreate is a subcommand `records token create` -- Issue a revocable scoped agent Bearer token.
//
// Flags:
//
//	dataDir:    --data-dir           Persistent data directory
//	email:      --email              Account email address (required)
//	name:       --name               (default: "cli-agent") Token label
//	scopesCSV:  --scopes             Comma-separated scopes (defaults to standard agent scopes)
//	allowUncat: --allow-uncategorized (default: true) Permit private uncategorized access
//	groupsCSV:  --groups             Comma-separated allowed group UUIDs
//	storiesCSV: --stories            Comma-separated workflow permission story IDs
//	groupMode:  --group-access-mode  all, selected, or none (defaults to legacy group list semantics)
func TokenCreate(dataDir string, email string, name string, scopesCSV string, allowUncat bool, groupsCSV string, storiesCSV string, groupMode string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	raw, tok, err := svc.CreateAgentTokenByEmail(ctx, email, records.CreateAgentTokenInput{
		Name:               name,
		Scopes:             splitCSV(scopesCSV),
		PermissionStories:  splitCSV(storiesCSV),
		GroupAccessMode:    groupMode,
		AllowedGroupIDs:    splitCSV(groupsCSV),
		AllowUncategorized: &allowUncat,
	})
	if err != nil {
		return err
	}
	fmt.Printf("token_id=%s\nagent_token=%s\n", tok.ID, raw)
	return nil
}

// TokenRotate is a subcommand `records token rotate` -- Atomically regenerate an active agent Bearer token secret while preserving its ID and permissions.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
//	email:   --email    Account email address (required)
//	tokenID: --token-id Existing agent token UUID (required)
func TokenRotate(dataDir string, email string, tokenID string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	raw, tok, err := svc.RotateAgentTokenByEmail(ctx, email, tokenID)
	if err != nil {
		return err
	}
	fmt.Printf("token_id=%s\nagent_token=%s\n", tok.ID, raw)
	return nil
}

// MCP is a subcommand `records mcp` -- Run an authenticated stdio MCP server over stdin/stdout.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
//	token:   --token    Agent Bearer token (or set RECORDS_AGENT_TOKEN)
func MCP(dataDir string, token string) error {
	rawTok := strings.TrimSpace(token)
	if rawTok == "" {
		rawTok = strings.TrimSpace(os.Getenv("RECORDS_AGENT_TOKEN"))
	}
	if rawTok == "" {
		return fmt.Errorf("agent token is required (--token or RECORDS_AGENT_TOKEN)")
	}

	cfg := loadConfig(dataDir)
	logger, err := NewLogger(os.Stderr, cfg.LogLevel)
	if err != nil {
		return err
	}
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	actor, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		return err
	}

	srv := mcpserver.NewLocalServer(svc)
	return srv.Run(api.WithActor(ctx, actor), &mcp.StdioTransport{})
}

// Config is a subcommand `records config` -- Print effective runtime configuration with secrets redacted.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
func Config(dataDir string) error {
	cfg := loadConfig(dataDir)
	fmt.Print(FormatRedactedConfig(cfg, os.Getenv))
	return nil
}

// ScenarioCmd is a command `records scenario` -- Run disposable txtar scenarios for interactive dogfooding or verification.
type ScenarioCmd struct{}

// ScenarioServe is a subcommand `records scenario serve` -- Start an interactive loopback server seeded with a disposable txtar scenario.
//
// Flags:
//
//	listen:  --listen   (default: "127.0.0.1:8080") Loopback HTTP listen address
//	dataDir: --data-dir Optional directory for scenario database/blobs (refuses if records.db exists; temp dir cleaned on exit when unset)
//	files:   @1...      (min: 0, max: 1) Optional path to a .txtar scenario file (defaults to embedded dogfood fixture)
func ScenarioServe(listen string, dataDir string, files ...string) error {
	if err := scenario.ValidateLoopbackAddr(listen); err != nil {
		return err
	}
	var path string
	if len(files) > 0 {
		path = files[0]
	}
	ar, err := scenario.LoadArchive(path)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	loaded, err := scenario.ApplyInto(ctx, ar, dataDir)
	if err != nil {
		return err
	}
	defer loaded.Cleanup()

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	boundAddr := ln.Addr().String()

	apiSrv := api.NewServer(loaded.Service, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		CookieSecure:   false,
		PublicURL:      "http://" + boundAddr,
		OpenAPISpec:    docs.OpenAPISpec,
		MCPHandler:     mcpserver.NewHTTPHandler(loaded.Service),
		WebHandler:     web.NewAppHandler(loaded.Service, web.Config{CookieSecure: false, PublicURL: "http://" + boundAddr, MaxUploadBytes: 50 << 20}),
	})

	httpSrv := &http.Server{
		Addr:              listen,
		Handler:           apiSrv,
		ReadHeaderTimeout: 15 * time.Second,
	}

	fmt.Printf("Records interactive scenario server (%s)\n", loaded.Spec.Name)
	if strings.TrimSpace(dataDir) == "" {
		fmt.Printf("Disposable data dir : %s (cleaned up on exit)\n", loaded.TempDir)
	} else {
		fmt.Printf("Scenario data dir   : %s\n", loaded.TempDir)
	}
	fmt.Printf("Web UI              : http://%s/\n", boundAddr)
	fmt.Printf("OpenAPI spec        : http://%s/openapi.yaml\n", boundAddr)
	fmt.Printf("MCP Streamable HTTP : http://%s/mcp\n", boundAddr)
	fmt.Println("Disposable logins   :")
	for _, u := range loaded.Spec.Users {
		fmt.Printf("  - %s (%s) / password: %s\n", u.Email, u.DisplayName, u.Password)
	}
	if len(loaded.Tokens) > 0 {
		fmt.Println("Disposable MCP tokens:")
		for _, t := range loaded.Spec.Tokens {
			if issued, ok := loaded.Tokens[t.Ref]; ok {
				fmt.Printf("  - %s (%s): Authorization: Bearer %s\n", issued.Name, issued.Ref, issued.RawToken)
			}
		}
	}
	fmt.Println("Press Ctrl-C to stop and remove disposable data.")

	return serveListener(ctx, ln, httpSrv, 5*time.Second)
}

// ScenarioApply is a subcommand `records scenario apply` -- Apply a txtar scenario into a fresh disposable database and report seeded entities.
//
// Flags:
//
//	files: @1... (min: 0, max: 1) Optional path to a .txtar scenario file (defaults to embedded dogfood fixture)
func ScenarioApply(files ...string) error {
	var path string
	if len(files) > 0 {
		path = files[0]
	}
	ar, err := scenario.LoadArchive(path)
	if err != nil {
		return err
	}
	ctx := context.Background()
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		return err
	}
	defer loaded.Cleanup()

	fmt.Printf("applied scenario %q: users=%d groups=%d cases=%d tokens=%d\n",
		loaded.Spec.Name, len(loaded.Users), len(loaded.Groups), len(loaded.Cases), len(loaded.Tokens))
	return nil
}

// ScenarioVerify is a subcommand `records scenario verify` -- Apply a txtar scenario in a disposable database and verify all assertions.
//
// Flags:
//
//	files: @1... (min: 0, max: 1) Optional path to a .txtar scenario file (defaults to embedded dogfood fixture)
func ScenarioVerify(files ...string) error {
	var path string
	if len(files) > 0 {
		path = files[0]
	}
	ar, err := scenario.LoadArchive(path)
	if err != nil {
		return err
	}
	ctx := context.Background()
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		return err
	}
	defer loaded.Cleanup()

	if err := loaded.Verify(ctx); err != nil {
		return err
	}
	fmt.Printf("verified scenario %q (%d assertions passed)\n", loaded.Spec.Name, len(loaded.Spec.Assertions))
	return nil
}

// SkillCmd is a command `records skill` -- Discover, export, or install the bundled Records agent skill.
type SkillCmd struct{}

// SkillExport is a subcommand `records skill export` -- Export the canonical Records agent skill to stdout or a directory.
//
// Flags:
//
//	output: --output Optional directory to export complete records/ skill bundle into (defaults to printing SKILL.md to stdout)
func SkillExport(output string) error {
	if strings.TrimSpace(output) == "" {
		return skill.ExportStdout(os.Stdout)
	}
	dest, err := skill.ExportDir(output)
	if err != nil {
		return err
	}
	fmt.Printf("exported skill bundle to %s\n", dest)
	return nil
}

// SkillInstall is a subcommand `records skill install` -- Install the bundled Records agent skill offline without overwriting existing files.
//
// Flags:
//
//	scope: --scope (default: "project") Target installation scope: project or user
//	agent: --agent (default: "common") Target agent: common, gemini, antigravity, codex, or claude
func SkillInstall(scope string, agent string) error {
	dest, err := skill.Install(scope, agent, os.Getwd, os.UserHomeDir)
	if err != nil {
		return err
	}
	fmt.Printf("installed skill to %s\n", dest)
	return nil
}

// OAuthCmd is a command `records oauth` -- Manage OAuth 2.1 clients and active grants for remote MCP access.
type OAuthCmd struct{}

// OAuthClientCreate is a subcommand `records oauth client-create` -- Register an OAuth 2.1 client for a local account.
//
// Flags:
//
//	dataDir:     --data-dir            Persistent data directory
//	email:       --email               Owner account email address (required)
//	name:        --name                Client display name (required)
//	redirectCSV: --redirect-uri        Exact callback redirect URI(s), comma-separated (required)
//	public:      --public              Register a public client (PKCE S256 only, no secret)
//	scopesCSV:   --scopes              Comma-separated OAuth scopes (defaults to safe remote agent scopes; never human:approve)
//	groupsCSV:   --groups              Comma-separated allowed group UUID ceiling
//	storiesCSV:  --stories             Comma-separated workflow permission story IDs
//	groupMode:   --group-access-mode   all, selected, or none (defaults to legacy group list semantics)
//	allowUncat:  --allow-uncategorized (default: true) Permit private uncategorized access ceiling
func OAuthClientCreate(dataDir string, email string, name string, redirectCSV string, public bool, scopesCSV string, groupsCSV string, allowUncat bool, storiesCSV string, groupMode string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	authMethod := "client_secret_basic"
	if public {
		authMethod = "none"
	}
	client, secret, err := svc.CreateOAuthClientByEmail(ctx, email, records.CreateOAuthClientInput{
		Name:                    name,
		RedirectURIs:            splitCSV(redirectCSV),
		TokenEndpointAuthMethod: authMethod,
		Scopes:                  splitCSV(scopesCSV),
		PermissionStories:       splitCSV(storiesCSV),
		GroupAccessMode:         groupMode,
		AllowedGroupIDs:         splitCSV(groupsCSV),
		AllowUncategorized:      &allowUncat,
	})
	if err != nil {
		return err
	}
	fmt.Printf("client_id=%s\n", client.ID)
	if secret != "" {
		fmt.Printf("client_secret=%s\n", secret)
	}
	fmt.Printf("auth_method=%s\n", client.TokenEndpointAuthMethod)
	fmt.Printf("redirect_uris=%s\n", strings.Join(client.RedirectURIs, ","))
	fmt.Printf("scopes=%s\n", strings.Join(client.Scopes, ","))
	return nil
}

// OAuthClientList is a subcommand `records oauth client-list` -- List registered OAuth 2.1 clients.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
func OAuthClientList(dataDir string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	clients, err := svc.ListAllOAuthClients(ctx)
	if err != nil {
		return err
	}
	if len(clients) == 0 {
		fmt.Println("no OAuth clients registered")
		return nil
	}
	for _, c := range clients {
		status := "active"
		if c.RevokedAt != "" {
			status = "revoked"
		}
		fmt.Printf("client_id=%s name=%q source=%s auth=%s status=%s redirects=%s scopes=%s group_access_mode=%s groups=%s allow_uncategorized=%t\n",
			c.ID, c.Name, c.RegistrationSource, c.TokenEndpointAuthMethod, status, strings.Join(c.RedirectURIs, ","), strings.Join(c.Scopes, ","), c.GroupAccessMode, strings.Join(c.AllowedGroupIDs, ","), c.AllowUncategorized)
	}
	return nil
}

// OAuthClientRevoke is a subcommand `records oauth client-revoke` -- Revoke an OAuth 2.1 client and all derived grants/tokens.
//
// Flags:
//
//	dataDir:  --data-dir  Persistent data directory
//	clientID: --client-id OAuth client ID (required)
func OAuthClientRevoke(dataDir string, clientID string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	if err := svc.RevokeOAuthClientByID(ctx, clientID); err != nil {
		return err
	}
	fmt.Printf("revoked oauth client %s\n", clientID)
	return nil
}

// OAuthClientRotateSecret is a subcommand `records oauth client-rotate-secret` -- Atomically regenerate a confidential OAuth client secret while keeping its App ID (client_id) stable.
//
// Flags:
//
//	dataDir:      --data-dir      Persistent data directory
//	clientID:     --client-id     OAuth client ID (required)
//	revokeGrants: --revoke-grants (default: true) Revoke existing grants and tokens issued to this client
func OAuthClientRotateSecret(dataDir string, clientID string, revokeGrants bool) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	client, secret, err := svc.RotateOAuthClientSecretByID(ctx, clientID, revokeGrants)
	if err != nil {
		return err
	}
	fmt.Printf("client_id=%s\nclient_secret=%s\ngrants_revoked=%v\n", client.ID, secret, revokeGrants)
	return nil
}

// OAuthGrantList is a subcommand `records oauth grant-list` -- List OAuth 2.1 grants for a local account.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
//	email:   --email    Account email address (required)
func OAuthGrantList(dataDir string, email string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	grants, err := svc.ListOAuthGrantsByEmail(ctx, email)
	if err != nil {
		return err
	}
	if len(grants) == 0 {
		fmt.Println("no OAuth grants found")
		return nil
	}
	for _, g := range grants {
		status := "active"
		if g.RevokedAt != "" {
			status = "revoked"
		}
		fmt.Printf("grant_id=%s client_id=%s client_name=%q resource=%s status=%s scopes=%s group_access_mode=%s groups=%s allow_uncategorized=%t\n",
			g.ID, g.ClientID, g.ClientName, g.Resource, status, strings.Join(g.Scopes, ","), g.GroupAccessMode, strings.Join(g.AllowedGroupIDs, ","), g.AllowUncategorized)
	}
	return nil
}

// OAuthGrantRevoke is a subcommand `records oauth grant-revoke` -- Revoke an OAuth 2.1 grant and all derived tokens.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
//	grantID: --grant-id OAuth grant ID (required)
func OAuthGrantRevoke(dataDir string, grantID string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	if err := svc.RevokeOAuthGrantByID(ctx, grantID); err != nil {
		return err
	}
	fmt.Printf("revoked oauth grant %s\n", grantID)
	return nil
}

// BackupCreate is a subcommand `records backup create` -- Create a consistent online SQLite backup and referenced blob archive with SHA-256 manifest.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
//	output:  --output   Destination .tar.gz archive path (required)
func BackupCreate(dataDir string, output string) error {
	if strings.TrimSpace(output) == "" {
		return fmt.Errorf("--output archive path is required")
	}
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	svc, err := cfg.openRecords(ctx)
	if err != nil {
		return err
	}
	defer svc.Close()

	manifest, err := svc.BackupToArchive(ctx, output)
	if err != nil {
		return err
	}
	fmt.Printf("backup created: %s (db_sha256=%s blobs=%d)\n", output, manifest.DBSHA256, len(manifest.Blobs))
	return nil
}

// BackupRestore is a subcommand `records backup restore` -- Verify checksums and restore a backup archive into a fresh empty data directory.
//
// Flags:
//
//	archive: --archive  Source .tar.gz backup archive path (required)
//	dataDir: --data-dir Fresh empty destination data directory (required)
func BackupRestore(archive string, dataDir string) error {
	if strings.TrimSpace(archive) == "" || strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("--archive and --data-dir are required")
	}
	ctx := context.Background()
	manifest, err := records.RestoreFromArchive(ctx, archive, dataDir)
	if err != nil {
		return err
	}
	fmt.Printf("backup restored into %s (db_sha256=%s blobs=%d)\n", dataDir, manifest.DBSHA256, len(manifest.Blobs))
	return nil
}
