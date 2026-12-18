package db

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/id"
	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var migrateMu sync.Mutex

// Open opens (or creates) the SQLite database at path with WAL mode, foreign keys,
// busy_timeout, and runs embedded Goose migrations.
func Open(ctx context.Context, dbPath string) (*sql.DB, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	dsn := dbPath
	if dbPath == ":memory:" {
		dsn = "file:memdb1?mode=memory&cache=shared&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	} else {
		dsn = fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)", dbPath)
	}

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// SQLite WAL with single writer connection avoids SQLITE_BUSY under concurrent goroutines.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	if err := Migrate(ctx, sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}

	if err := ensureInstanceMeta(ctx, sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}

	return sqlDB, nil
}

// MigrateTo applies embedded Goose migrations up to targetVersion (or all if targetVersion <= 0).
func MigrateTo(ctx context.Context, sqlDB *sql.DB, targetVersion int64) error {
	migrateMu.Lock()
	defer migrateMu.Unlock()

	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("migrations subfs: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, sqlDB, sub)
	if err != nil {
		return fmt.Errorf("create goose provider: %w", err)
	}
	if targetVersion > 0 {
		if _, err := provider.UpTo(ctx, targetVersion); err != nil {
			return fmt.Errorf("apply goose migrations up to %d: %w", targetVersion, err)
		}
		return nil
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply goose migrations: %w", err)
	}
	return nil
}

// Migrate runs embedded Goose migrations against sqlDB.
func Migrate(ctx context.Context, sqlDB *sql.DB) error {
	return MigrateTo(ctx, sqlDB, 0)
}

func ensureInstanceMeta(ctx context.Context, sqlDB *sql.DB) error {
	q := sqlc.New(sqlDB)
	existing, err := q.GetInstanceID(ctx)
	if err == nil && existing != "" {
		return nil
	}
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("query instance_meta: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := q.SeedInstanceMeta(ctx, sqlc.SeedInstanceMetaParams{
		InstanceID: id.New(),
		CreatedAt:  now,
	}); err != nil {
		return fmt.Errorf("seed instance_meta: %w", err)
	}
	return nil
}

// InstanceID returns the persisted installation UUID.
func InstanceID(ctx context.Context, sqlDB *sql.DB) (string, error) {
	return sqlc.New(sqlDB).GetInstanceID(ctx)
}
