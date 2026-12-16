// Copyright Contributors to the Open Cluster Management project
package database

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgconn"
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

// verifyFull reports whether the connection must verify the server certificate
// and hostname. Supplying a CA certificate implies that intent, so it enables
// verify-full on its own.
func verifyFull(cfg *config.Config) bool {
	return cfg.DBSSLVerifyFull || cfg.DBSSLRootCert != ""
}

// tlsConnParams preserves the default TLS behavior and enforces verify-full
// when requested. An empty sslrootcert selects system roots.
func tlsConnParams(cfg *config.Config) string {
	if !verifyFull(cfg) {
		return " sslmode=require"
	}

	return " sslmode=verify-full sslrootcert=" + quoteDSNValue(cfg.DBSSLRootCert)
}

// validateVerifyFullTLS ensures the primary connection and all fallback
// targets verify the server certificate and hostname.
func validateVerifyFullTLS(connConfig *pgx.ConnConfig) error {
	if err := validateTLSTarget(connConfig.Host, connConfig.Port, connConfig.TLSConfig); err != nil {
		return err
	}
	for i, fallback := range connConfig.Fallbacks {
		if err := validateTLSTarget(fallback.Host, fallback.Port, fallback.TLSConfig); err != nil {
			return fmt.Errorf("fallback host %d: %w", i+1, err)
		}
	}
	return nil
}

func validateTLSTarget(host string, port uint16, tlsConfig *tls.Config) error {
	if host == "" {
		return errors.New("database host is empty")
	}
	// Reuse pgconn's own rule so this matches the branch that drops TLS.
	if network, _ := pgconn.NetworkAddress(host, port); network != "tcp" {
		return fmt.Errorf("host %q is a Unix socket, which cannot use TLS", host)
	}
	if tlsConfig == nil {
		return fmt.Errorf("host %q has no TLS configuration", host)
	}
	if tlsConfig.InsecureSkipVerify {
		return fmt.Errorf("host %q would skip server certificate verification", host)
	}
	if tlsConfig.ServerName != host {
		return fmt.Errorf("host %q has an unexpected TLS server name %q", host, tlsConfig.ServerName)
	}
	return nil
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
	if verifyFull(cfg) {
		if err := validateVerifyFullTLS(connConfig); err != nil {
			return nil, err
		}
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
	if verifyFull(cfg) {
		if err := validateVerifyFullTLS(poolConfig.ConnConfig); err != nil {
			return nil, err
		}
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
