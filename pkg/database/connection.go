// Copyright Contributors to the Open Cluster Management project
package database

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v4"
	pgxpool "github.com/jackc/pgx/v4/pgxpool"
	"github.com/stolostron/search-v2-api/pkg/config"
	"github.com/stolostron/search-v2-api/pkg/metrics"
	"k8s.io/klog/v2"
)

var pool *pgxpool.Pool
var timeLastPing time.Time

// Checks new connection is healthy before using it.
func afterConnect(ctx context.Context, c *pgx.Conn) error {
	if err := c.Ping(ctx); err != nil {
		klog.V(7).Info("New DB connection from pool was unhealthy. ", err)
		return err
	}
	return nil
}

// Checks idle connection is healthy before using it.
func beforeAcquire(ctx context.Context, c *pgx.Conn) bool {
	if err := c.Ping(ctx); err != nil {
		klog.V(7).Info("Idle DB connection from pool is unhealthy, destroying it. ", err)
		return false
	}
	return true
}

// tlsConnParams preserves internal TLS behavior and enforces
// certificate verification for external PostgreSQL connections.
// pgx v4 uses the system trust store when sslrootcert is omitted.
func tlsConnParams(cfg *config.Config) string {
	if !cfg.ExternalDBEnabled {
		return " sslmode=require"
	}

	params := " sslmode=verify-full"
	if cfg.DBSSLRootCert != "" {
		params += " sslrootcert=" + quoteDSNValue(cfg.DBSSLRootCert)
	}
	return params
}

var dsnValueEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

// quoteDSNValue escapes and quotes a DSN value to prevent
// special characters from being interpreted as connection parameters.
func quoteDSNValue(value string) string {
	return "'" + dsnValueEscaper.Replace(value) + "'"
}

// buildDBConnString builds a credential-free DSN shared by
// the connection pool and subscription listener.
func buildDBConnString(cfg *config.Config) string {
	return fmt.Sprint(
		"host=", quoteDSNValue(cfg.DBHost),
		" port=", cfg.DBPort,
		tlsConnParams(cfg),
	)
}

// applyDBCredentials sets connection fields directly to preserve
// whitespace and special characters in credentials.
func applyDBCredentials(connConfig *pgx.ConnConfig, cfg *config.Config) {
	connConfig.User = cfg.DBUser
	connConfig.Password = cfg.DBPass
	connConfig.Database = cfg.DBName
}

// newConnConfig builds the subscription listener's connection config.
func newConnConfig(cfg *config.Config) (*pgx.ConnConfig, error) {
	connConfig, err := pgx.ParseConfig(buildDBConnString(cfg))
	if err != nil {
		return nil, err
	}
	applyDBCredentials(connConfig, cfg)
	return connConfig, nil
}

// newPoolConfig builds the configuration for the connection pool.
func newPoolConfig(cfg *config.Config) (*pgxpool.Config, error) {
	poolConfig, err := pgxpool.ParseConfig(buildDBConnString(cfg))
	if err != nil {
		return nil, err
	}
	applyDBCredentials(poolConfig.ConnConfig, cfg)
	return poolConfig, nil
}

func initializePool(ctx context.Context) {
	cfg := config.Cfg

	klog.V(1).Infof("Initializing connection to PostgreSQL using: %s", buildDBConnString(cfg))

	config, configErr := newPoolConfig(cfg)
	if configErr != nil {
		klog.Error("Error parsing database connection configuration.", configErr)
		metrics.DBConnectionFailed.Inc()
		return
	}

	config.ConnConfig.BuildStatementCache = nil // Disable statement cache to reduce connection memory usage.
	config.AfterConnect = afterConnect          // Checks new connection health before using it.
	config.BeforeAcquire = beforeAcquire        // Checks idle connection health before using it.
	// Add jitter to prevent all connections from being closed at same time.
	config.MaxConnLifetimeJitter = time.Duration(cfg.DBMaxConnLifeJitter) * time.Millisecond
	config.MaxConns = int32(cfg.DBMaxConns)
	config.MaxConnIdleTime = time.Duration(cfg.DBMaxConnIdleTime) * time.Millisecond
	config.MaxConnLifetime = time.Duration(cfg.DBMaxConnLifeTime) * time.Millisecond
	config.MinConns = int32(cfg.DBMinConns)

	// klog.V(1).Infof("Using pgxpool.Config %+v", config)

	conn, err := pgxpool.ConnectConfig(ctx, config)
	if err != nil {
		klog.Errorf("Unable to connect to database: %+v\n", err)
		metrics.DBConnectionFailed.Inc()
	} else {
		klog.Info("Successfully connected to database!")
	}
	pool = conn
}

func GetConnPool(ctx context.Context) *pgxpool.Pool {
	if pool == nil {
		initializePool(ctx)
	}

	if pool != nil {
		// Skip database ping if checked less than 1 second ago.
		if time.Since(timeLastPing) < time.Second {
			return pool
		}
		err := pool.Ping(ctx)
		if err != nil {
			klog.Error("Unable to get a healthy database connection. ", err)
			metrics.DBConnectionFailed.Inc()
			return nil
		}
		timeLastPing = time.Now()
		klog.V(5).Info("Database pool connection is healthy.")
	}
	return pool
}
