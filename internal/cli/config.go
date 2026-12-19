package cli

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// AppConfig holds resolved runtime settings across CLI invocations.
type AppConfig struct {
	Listen        string
	DataDir       string
	DBPath        string
	BlobsDir      string
	MaxUploadMB   int64
	CookieSecure  bool
	LeaseMinutes  int
	PublicURL     string
	OAuthAllowDCR bool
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
	return AppConfig{
		Listen:        listen,
		DataDir:       dataDir,
		DBPath:        dbPath,
		BlobsDir:      blobsDir,
		MaxUploadMB:   maxMB,
		CookieSecure:  cookieSecure,
		LeaseMinutes:  leaseMins,
		PublicURL:     publicURL,
		OAuthAllowDCR: oauthAllowDCR,
	}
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
		"RECORDS_LISTEN=%s\nRECORDS_DATA_DIR=%s\nRECORDS_DB_PATH=%s\nRECORDS_BLOBS_DIR=%s\nRECORDS_MAX_UPLOAD_MB=%d\nRECORDS_COOKIE_SECURE=%v\nRECORDS_LEASE_MINUTES=%d\nRECORDS_PUBLIC_URL=%s\nRECORDS_OAUTH_ALLOW_DCR=%v\nRECORDS_AGENT_TOKEN=%s\nRECORDS_BOOTSTRAP_PASSWORD=%s\n",
		cfg.Listen, cfg.DataDir, cfg.DBPath, cfg.BlobsDir, cfg.MaxUploadMB, cfg.CookieSecure, cfg.LeaseMinutes,
		cfg.PublicURL, cfg.OAuthAllowDCR,
		redact("RECORDS_AGENT_TOKEN"), redact("RECORDS_BOOTSTRAP_PASSWORD"),
	)
}
