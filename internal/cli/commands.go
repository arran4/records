package cli

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/arran4/records/docs"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/scenario"
	"github.com/arran4/records/internal/service"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/internal/web"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type appConfig struct {
	Listen       string
	DataDir      string
	DBPath       string
	BlobsDir     string
	MaxUploadMB  int64
	CookieSecure bool
	LeaseMinutes int
}

func loadConfig(dataDirOverride string) appConfig {
	dataDir := strings.TrimSpace(dataDirOverride)
	if dataDir == "" {
		dataDir = strings.TrimSpace(os.Getenv("RECORDS_DATA_DIR"))
	}
	if dataDir == "" {
		dataDir = "./data"
	}
	listen := strings.TrimSpace(os.Getenv("RECORDS_LISTEN"))
	if listen == "" {
		listen = ":8080"
	}
	dbPath := strings.TrimSpace(os.Getenv("RECORDS_DB_PATH"))
	if dbPath == "" {
		dbPath = filepath.Join(dataDir, "records.db")
	}
	blobsDir := strings.TrimSpace(os.Getenv("RECORDS_BLOBS_DIR"))
	if blobsDir == "" {
		blobsDir = filepath.Join(dataDir, "blobs")
	}
	maxMB := int64(50)
	if v, err := strconv.ParseInt(os.Getenv("RECORDS_MAX_UPLOAD_MB"), 10, 64); err == nil && v > 0 {
		maxMB = v
	}
	cookieSecure := strings.EqualFold(os.Getenv("RECORDS_COOKIE_SECURE"), "true") || os.Getenv("RECORDS_COOKIE_SECURE") == "1"
	leaseMins := 10
	if v, err := strconv.Atoi(os.Getenv("RECORDS_LEASE_MINUTES")); err == nil && v > 0 {
		leaseMins = v
	}
	return appConfig{
		Listen:       listen,
		DataDir:      dataDir,
		DBPath:       dbPath,
		BlobsDir:     blobsDir,
		MaxUploadMB:  maxMB,
		CookieSecure: cookieSecure,
		LeaseMinutes: leaseMins,
	}
}

func openService(ctx context.Context, cfg appConfig) (*service.Service, func(), error) {
	sqlDB, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		return nil, nil, err
	}
	blobs, err := storage.New(cfg.BlobsDir, cfg.MaxUploadMB<<20)
	if err != nil {
		_ = sqlDB.Close()
		return nil, nil, err
	}
	svc, err := service.New(ctx, sqlDB, blobs, service.Config{
		LeaseDuration: time.Duration(cfg.LeaseMinutes) * time.Minute,
	})
	if err != nil {
		_ = sqlDB.Close()
		return nil, nil, err
	}
	cleanup := func() { _ = sqlDB.Close() }
	return svc, cleanup, nil
}

// Serve is a subcommand `records serve` -- Start the Records HTTP, REST, MCP, and embedded web UI server.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
//	listen:  --listen   HTTP listen address (default from RECORDS_LISTEN or :8080)
func Serve(dataDir string, listen string) error {
	cfg := loadConfig(dataDir)
	if strings.TrimSpace(listen) != "" {
		cfg.Listen = strings.TrimSpace(listen)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	svc, cleanup, err := openService(ctx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	apiSrv := api.NewServer(svc, api.ServerConfig{
		MaxUploadBytes: cfg.MaxUploadMB << 20,
		CookieSecure:   cfg.CookieSecure,
		OpenAPISpec:    docs.OpenAPISpec,
		MCPHandler:     mcpserver.NewHTTPHandler(svc),
		WebHandler:     web.NewHandler(),
	})

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           apiSrv,
		ReadHeaderTimeout: 15 * time.Second,
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	logger.Info("records server starting",
		"listen", cfg.Listen,
		"data_dir", cfg.DataDir,
		"instance_id", svc.InstanceID(),
	)

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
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
	svc, cleanup, err := openService(ctx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	acc, err := svc.Bootstrap(ctx, service.BootstrapInput{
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
	svc, cleanup, err := openService(ctx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	acc, err := svc.CreateUser(ctx, nil, service.BootstrapInput{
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
func TokenCreate(dataDir string, email string, name string, scopesCSV string, allowUncat bool, groupsCSV string) error {
	cfg := loadConfig(dataDir)
	ctx := context.Background()
	sqlDB, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer sqlDB.Close()

	cleanEmail := strings.TrimSpace(strings.ToLower(email))
	var accountID, displayName, selfContactID string
	var isAdminInt int
	if err := sqlDB.QueryRowContext(ctx, `SELECT id, display_name, self_contact_id, is_admin FROM accounts WHERE email = ?`, cleanEmail).
		Scan(&accountID, &displayName, &selfContactID, &isAdminInt); err != nil {
		return fmt.Errorf("lookup account %q: %w", email, err)
	}

	blobs, err := storage.New(cfg.BlobsDir, cfg.MaxUploadMB<<20)
	if err != nil {
		return err
	}
	svc, err := service.New(ctx, sqlDB, blobs, service.Config{})
	if err != nil {
		return err
	}

	var scopes []string
	if strings.TrimSpace(scopesCSV) != "" {
		for _, s := range strings.Split(scopesCSV, ",") {
			if t := strings.TrimSpace(s); t != "" {
				scopes = append(scopes, t)
			}
		}
	}
	var groups []string
	if strings.TrimSpace(groupsCSV) != "" {
		for _, g := range strings.Split(groupsCSV, ",") {
			if t := strings.TrimSpace(g); t != "" {
				groups = append(groups, t)
			}
		}
	}
	actor := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          accountID,
		DisplayName:        displayName,
		Email:              cleanEmail,
		SelfContactID:      selfContactID,
		AllowUncategorized: true,
		IsAdmin:            isAdminInt != 0,
	}
	raw, tok, err := svc.CreateAgentToken(ctx, actor, service.CreateAgentTokenInput{
		Name:               name,
		Scopes:             scopes,
		AllowedGroupIDs:    groups,
		AllowUncategorized: &allowUncat,
	})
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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	svc, cleanup, err := openService(ctx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	actor, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		return err
	}

	srv := mcpserver.NewServer(svc)
	return srv.Run(api.WithActor(ctx, actor), &mcp.StdioTransport{})
}

// Config is a subcommand `records config` -- Print effective runtime configuration with secrets redacted.
//
// Flags:
//
//	dataDir: --data-dir Persistent data directory
func Config(dataDir string) error {
	cfg := loadConfig(dataDir)
	redact := func(env string) string {
		if os.Getenv(env) != "" {
			return "[REDACTED]"
		}
		return "(unset)"
	}
	fmt.Printf("RECORDS_LISTEN=%s\n", cfg.Listen)
	fmt.Printf("RECORDS_DATA_DIR=%s\n", cfg.DataDir)
	fmt.Printf("RECORDS_DB_PATH=%s\n", cfg.DBPath)
	fmt.Printf("RECORDS_BLOBS_DIR=%s\n", cfg.BlobsDir)
	fmt.Printf("RECORDS_MAX_UPLOAD_MB=%d\n", cfg.MaxUploadMB)
	fmt.Printf("RECORDS_COOKIE_SECURE=%v\n", cfg.CookieSecure)
	fmt.Printf("RECORDS_LEASE_MINUTES=%d\n", cfg.LeaseMinutes)
	fmt.Printf("RECORDS_AGENT_TOKEN=%s\n", redact("RECORDS_AGENT_TOKEN"))
	fmt.Printf("RECORDS_BOOTSTRAP_PASSWORD=%s\n", redact("RECORDS_BOOTSTRAP_PASSWORD"))
	return nil
}

// ScenarioCmd is a command `records scenario` -- Run disposable txtar scenarios for interactive dogfooding or verification.
type ScenarioCmd struct{}

// ScenarioServe is a subcommand `records scenario serve` -- Start an interactive loopback server seeded with a disposable txtar scenario.
//
// Flags:
//
//	listen: --listen (default: "127.0.0.1:8080") Loopback HTTP listen address
//	files:  @1...    (min: 0, max: 1) Optional path to a .txtar scenario file (defaults to embedded dogfood fixture)
func ScenarioServe(listen string, files ...string) error {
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

	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		return err
	}
	defer loaded.Cleanup()

	apiSrv := api.NewServer(loaded.Service, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		CookieSecure:   false,
		OpenAPISpec:    docs.OpenAPISpec,
		MCPHandler:     mcpserver.NewHTTPHandler(loaded.Service),
		WebHandler:     web.NewHandler(),
	})

	httpSrv := &http.Server{
		Addr:              listen,
		Handler:           apiSrv,
		ReadHeaderTimeout: 15 * time.Second,
	}

	fmt.Printf("Records interactive scenario server (%s)\n", loaded.Spec.Name)
	fmt.Printf("Disposable data dir : %s (cleaned up on exit)\n", loaded.TempDir)
	fmt.Printf("Web UI              : http://%s/\n", listen)
	fmt.Printf("OpenAPI spec        : http://%s/openapi.yaml\n", listen)
	fmt.Printf("MCP Streamable HTTP : http://%s/mcp\n", listen)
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

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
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
