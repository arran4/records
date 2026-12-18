package main

import (
	"context"
	"flag"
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

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	sub := "serve"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	}

	switch sub {
	case "serve":
		return cmdServe(rest)
	case "migrate":
		return cmdMigrate(rest)
	case "bootstrap":
		return cmdBootstrap(rest)
	case "user":
		return cmdUser(rest)
	case "token":
		return cmdToken(rest)
	case "mcp":
		return cmdMCP(rest)
	case "config":
		return cmdConfig(rest)
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown subcommand %q", sub)
	}
}

func printUsage() {
	fmt.Println(`records - self-hosted agent-first purchase, expense & warranty manager

Usage:
  records serve [--listen :8080] [--data-dir ./data]
  records migrate [--data-dir ./data]
  records bootstrap --email you@example.com --name You [--password ...] [--data-dir ./data]
  records user create --email alex@example.com --name Alex [--password ...] [--admin] [--data-dir ./data]
  records token create --email you@example.com --name agent [--scopes ...] [--allow-uncategorized=true] [--data-dir ./data]
  records mcp [--token <RECORDS_AGENT_TOKEN>] [--data-dir ./data]
  records config [--data-dir ./data]`)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Persistent data directory")
	listen := fs.String("listen", "", "HTTP listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := loadConfig(*dataDir)
	if *listen != "" {
		cfg.Listen = *listen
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

func cmdMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Persistent data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := loadConfig(*dataDir)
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

func cmdBootstrap(args []string) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Persistent data directory")
	email := fs.String("email", "", "Admin email")
	name := fs.String("name", "", "Display name")
	password := fs.String("password", "", "Password (or set RECORDS_BOOTSTRAP_PASSWORD)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pw := *password
	if pw == "" {
		pw = os.Getenv("RECORDS_BOOTSTRAP_PASSWORD")
	}
	cfg := loadConfig(*dataDir)
	ctx := context.Background()
	svc, cleanup, err := openService(ctx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	acc, err := svc.Bootstrap(ctx, service.BootstrapInput{
		Email:       *email,
		DisplayName: *name,
		Password:    pw,
	})
	if err != nil {
		return err
	}
	fmt.Printf("bootstrapped admin account id=%s email=%s\n", acc.ID, acc.Email)
	return nil
}

func cmdUser(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return fmt.Errorf("usage: records user create --email ... --name ... --password ... [--admin]")
	}
	fs := flag.NewFlagSet("user create", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Persistent data directory")
	email := fs.String("email", "", "User email")
	name := fs.String("name", "", "Display name")
	password := fs.String("password", "", "Password (or set RECORDS_USER_PASSWORD)")
	isAdmin := fs.Bool("admin", false, "Grant admin role")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	pw := *password
	if pw == "" {
		pw = os.Getenv("RECORDS_USER_PASSWORD")
	}
	cfg := loadConfig(*dataDir)
	ctx := context.Background()
	svc, cleanup, err := openService(ctx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	acc, err := svc.CreateUser(ctx, nil, service.BootstrapInput{
		Email:       *email,
		DisplayName: *name,
		Password:    pw,
	}, *isAdmin)
	if err != nil {
		return err
	}
	fmt.Printf("created user id=%s email=%s admin=%v\n", acc.ID, acc.Email, acc.IsAdmin)
	return nil
}

func cmdToken(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return fmt.Errorf("usage: records token create --email ... --name ... [--scopes ...]")
	}
	fs := flag.NewFlagSet("token create", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Persistent data directory")
	email := fs.String("email", "", "Account email")
	name := fs.String("name", "cli-agent", "Token label")
	scopesCSV := fs.String("scopes", "", "Comma-separated scopes (default standard agent scopes)")
	allowUncat := fs.Bool("allow-uncategorized", true, "Permit private uncategorized access")
	groupsCSV := fs.String("groups", "", "Comma-separated allowed group UUIDs")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cfg := loadConfig(*dataDir)
	ctx := context.Background()
	sqlDB, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer sqlDB.Close()

	var accountID, displayName, selfContactID string
	var isAdminInt int
	if err := sqlDB.QueryRowContext(ctx, `SELECT id, display_name, self_contact_id, is_admin FROM accounts WHERE email = ?`, strings.TrimSpace(strings.ToLower(*email))).
		Scan(&accountID, &displayName, &selfContactID, &isAdminInt); err != nil {
		return fmt.Errorf("lookup account %q: %w", *email, err)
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
	if strings.TrimSpace(*scopesCSV) != "" {
		for _, s := range strings.Split(*scopesCSV, ",") {
			if t := strings.TrimSpace(s); t != "" {
				scopes = append(scopes, t)
			}
		}
	}
	var groups []string
	if strings.TrimSpace(*groupsCSV) != "" {
		for _, g := range strings.Split(*groupsCSV, ",") {
			if t := strings.TrimSpace(g); t != "" {
				groups = append(groups, t)
			}
		}
	}
	actor := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          accountID,
		DisplayName:        displayName,
		Email:              *email,
		SelfContactID:      selfContactID,
		AllowUncategorized: true,
		IsAdmin:            isAdminInt != 0,
	}
	raw, tok, err := svc.CreateAgentToken(ctx, actor, service.CreateAgentTokenInput{
		Name:               *name,
		Scopes:             scopes,
		AllowedGroupIDs:    groups,
		AllowUncategorized: allowUncat,
	})
	if err != nil {
		return err
	}
	fmt.Printf("token_id=%s\nagent_token=%s\n", tok.ID, raw)
	return nil
}

func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Persistent data directory")
	token := fs.String("token", "", "Agent Bearer token (or set RECORDS_AGENT_TOKEN)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rawTok := strings.TrimSpace(*token)
	if rawTok == "" {
		rawTok = strings.TrimSpace(os.Getenv("RECORDS_AGENT_TOKEN"))
	}
	if rawTok == "" {
		return fmt.Errorf("agent token is required (--token or RECORDS_AGENT_TOKEN)")
	}

	cfg := loadConfig(*dataDir)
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

func cmdConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Persistent data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := loadConfig(*dataDir)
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
