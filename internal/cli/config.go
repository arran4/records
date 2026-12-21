package cli

import (
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
)

// AppConfig holds resolved runtime settings across CLI invocations.
type AppConfig struct {
	Listen           string
	DataDir          string
	DBPath           string
	BlobsDir         string
	MaxUploadMB      int64
	CookieSecure     bool
	LeaseMinutes     int
	PublicURL        string
	OAuthAllowDCR    bool
	OAuthDiagnostics bool
	LogLevel         string
}

// LoadConfig resolves runtime configuration using explicit flag overrides before environment defaults.
func LoadConfig(dataDirOverride string, getenv func(string) string) AppConfig {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	dataDir := strings.TrimSpace(dataDirOverride)
	if dataDir == "" {
		dataDir = strings.TrimSpace(getenv("RECORDS_DATA_DIR"))
	}
	if dataDir == "" {
		dataDir = "./data"
	}
	listen := strings.TrimSpace(getenv("RECORDS_LISTEN"))
	if listen == "" {
		listen = ":8080"
	}
	dbPath := strings.TrimSpace(getenv("RECORDS_DB_PATH"))
	if dbPath == "" {
		dbPath = filepath.Join(dataDir, "records.db")
	}
	blobsDir := strings.TrimSpace(getenv("RECORDS_BLOBS_DIR"))
	if blobsDir == "" {
		blobsDir = filepath.Join(dataDir, "blobs")
	}
	maxMB := int64(50)
	if v, err := strconv.ParseInt(getenv("RECORDS_MAX_UPLOAD_MB"), 10, 64); err == nil && v > 0 {
		maxMB = v
	}
	cookieSecure := strings.EqualFold(getenv("RECORDS_COOKIE_SECURE"), "true") || getenv("RECORDS_COOKIE_SECURE") == "1"
	leaseMins := 10
	if v, err := strconv.Atoi(getenv("RECORDS_LEASE_MINUTES")); err == nil && v > 0 {
		leaseMins = v
	}
	publicURL := strings.TrimSpace(getenv("RECORDS_PUBLIC_URL"))
	oauthAllowDCR := strings.EqualFold(getenv("RECORDS_OAUTH_ALLOW_DCR"), "true") || getenv("RECORDS_OAUTH_ALLOW_DCR") == "1"
	logLevel := strings.ToLower(strings.TrimSpace(getenv("RECORDS_LOG_LEVEL")))
	if logLevel == "" {
		logLevel = "info"
	}
	return AppConfig{
		Listen:           listen,
		DataDir:          dataDir,
		DBPath:           dbPath,
		BlobsDir:         blobsDir,
		MaxUploadMB:      maxMB,
		CookieSecure:     cookieSecure,
		LeaseMinutes:     leaseMins,
		PublicURL:        publicURL,
		OAuthAllowDCR:    oauthAllowDCR,
		OAuthDiagnostics: strings.EqualFold(strings.TrimSpace(getenv("RECORDS_OAUTH_DIAGNOSTICS")), "true") || getenv("RECORDS_OAUTH_DIAGNOSTICS") == "1",
		LogLevel:         logLevel,
	}
}

// ParseLogLevel converts a configured log level string into a slog.Level.
func ParseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid log level %q (use debug, info, warn, or error)", raw)
	}
}

// NewLogger constructs the structured text logger writing strictly to w (typically os.Stderr).
func NewLogger(w io.Writer, levelStr string) (*slog.Logger, error) {
	lvl, err := ParseLogLevel(levelStr)
	if err != nil {
		return nil, err
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl})), nil
}

// FormatRedactedConfig formats resolved configuration with sensitive environment values redacted.
func FormatRedactedConfig(cfg AppConfig, getenv func(string) string) string {
	redact := func(env string) string {
		if getenv != nil && getenv(env) != "" {
			return "[REDACTED]"
		}
		return "(unset)"
	}
	return fmt.Sprintf(
		"RECORDS_LISTEN=%s\nRECORDS_DATA_DIR=%s\nRECORDS_DB_PATH=%s\nRECORDS_BLOBS_DIR=%s\nRECORDS_MAX_UPLOAD_MB=%d\nRECORDS_COOKIE_SECURE=%v\nRECORDS_LEASE_MINUTES=%d\nRECORDS_LOG_LEVEL=%s\nRECORDS_PUBLIC_URL=%s\nRECORDS_OAUTH_ALLOW_DCR=%v\nRECORDS_OAUTH_DIAGNOSTICS=%v\nRECORDS_AGENT_TOKEN=%s\nRECORDS_BOOTSTRAP_PASSWORD=%s\n",
		cfg.Listen, cfg.DataDir, cfg.DBPath, cfg.BlobsDir, cfg.MaxUploadMB, cfg.CookieSecure, cfg.LeaseMinutes,
		cfg.LogLevel, cfg.PublicURL, cfg.OAuthAllowDCR, cfg.OAuthDiagnostics,
		redact("RECORDS_AGENT_TOKEN"), redact("RECORDS_BOOTSTRAP_PASSWORD"),
	)
}
