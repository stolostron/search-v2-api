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

// sslMode returns the configured sslmode. DB_SSL_MODE is validated at startup,
// so this only normalizes an unset or unrecognized value back to the default.
// Returning a known constant also keeps unvalidated input out of the DSN.
func sslMode(cfg *config.Config) string {
	switch cfg.DBSSLMode {
	case config.SSLModeVerifyCA, config.SSLModeVerifyFull:
		return cfg.DBSSLMode
	default:
		return config.SSLModeRequire
	}
}

// verifiesServer reports whether the selected sslmode authenticates the server
// and therefore must fail closed rather than connect without verification.
func verifiesServer(mode string) bool {
	return mode == config.SSLModeVerifyCA || mode == config.SSLModeVerifyFull
}

// verificationMode returns the guarantees the connection must actually meet.
// pgconn natively treats require with a root certificate as verify-ca, so that
// combination is validated as verify-ca. This only affects validation: the
// configured sslmode is still what gets sent, and the hostname stays unchecked.
func verificationMode(cfg *config.Config) string {
	mode := sslMode(cfg)
	if mode == config.SSLModeRequire && cfg.DBSSLRootCert != "" {
		return config.SSLModeVerifyCA
	}
	return mode
}

// tlsConnParams selects the sslmode and trust settings for the connection.
// The default mode keeps its existing behavior and sends no sslrootcert.
// Verification modes always send one, because an explicitly empty value
// selects the system trust store and overrides any ambient PGSSLROOTCERT.
func tlsConnParams(cfg *config.Config) string {
	mode := sslMode(cfg)
	if mode == config.SSLModeRequire && cfg.DBSSLRootCert == "" {
		return " sslmode=" + mode
	}

	return " sslmode=" + mode + " sslrootcert=" + quoteDSNValue(cfg.DBSSLRootCert)
}

// validateTLS ensures the primary connection and all fallback targets
// authenticate the server as required by the selected sslmode.
func validateTLS(mode string, connConfig *pgx.ConnConfig) error {
	if err := validateTLSTarget(mode, connConfig.Host, connConfig.Port, connConfig.TLSConfig); err != nil {
		return err
	}
	for i, fallback := range connConfig.Fallbacks {
		if err := validateTLSTarget(mode, fallback.Host, fallback.Port, fallback.TLSConfig); err != nil {
			return fmt.Errorf("fallback host %d: %w", i+1, err)
		}
	}
	return nil
}

func validateTLSTarget(mode, host string, port uint16, tlsConfig *tls.Config) error {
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
	// pgconn implements verify-ca with InsecureSkipVerify plus a callback that
	// verifies the chain, and deliberately does not check the hostname.
	if mode == config.SSLModeVerifyCA {
		if tlsConfig.VerifyPeerCertificate == nil {
			return fmt.Errorf("host %q has no certificate chain verification", host)
		}
		return nil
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
		"host=", quoteDSNValue(strings.TrimSpace(cfg.DBHost)),
		" port=", cfg.DBPort,
		// The API supplies DB_PASS directly, so don't use a password file.
		" passfile=''",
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
	if mode := verificationMode(cfg); verifiesServer(mode) {
		if err := validateTLS(mode, connConfig); err != nil {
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
	if mode := verificationMode(cfg); verifiesServer(mode) {
		if err := validateTLS(mode, poolConfig.ConnConfig); err != nil {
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
