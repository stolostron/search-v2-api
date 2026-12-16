// Copyright Contributors to the Open Cluster Management project
package database

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v4"
	pgxpool "github.com/jackc/pgx/v4/pgxpool"
	"github.com/stolostron/search-v2-api/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeTestCA writes a self-signed CA certificate under the given file name
// and returns its path.
func writeTestCA(t *testing.T, name string) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "search-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("creating certificate: %v", err)
	}

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatalf("writing certificate: %v", err)
	}
	return path
}

// The parsed driver configuration is what actually decides whether the server
// certificate is verified, so assert on that rather than on the string.
func Test_dbConnStringTLS(t *testing.T) {
	baseCfg := func() *config.Config {
		return &config.Config{DBHost: "pg.example.com", DBPort: 5432, DBName: "search", DBUser: "u", DBPass: "p"}
	}

	t.Run("default is unchanged", func(t *testing.T) {
		cfg := baseCfg()
		parsed, err := pgxpool.ParseConfig(buildDBConnString(cfg))
		require.NoError(t, err)
		require.NotNil(t, parsed.ConnConfig.TLSConfig)
		assert.Contains(t, buildDBConnString(cfg), " sslmode=require")
		// sslmode=require encrypts without verifying. Preserved deliberately:
		// the internal certificate is issued by the OpenShift service CA.
		assert.True(t, parsed.ConnConfig.TLSConfig.InsecureSkipVerify)
	})

	// A CA certificate is only useful for verification, so it enables
	// verify-full without also setting DB_SSL_VERIFY_FULL.
	t.Run("a root certificate alone enables verify-full", func(t *testing.T) {
		cfg := baseCfg()
		cfg.DBSSLRootCert = writeTestCA(t, "ca-only.crt")

		dsn := buildDBConnString(cfg)
		assert.Contains(t, dsn, " sslmode=verify-full")
		assert.Contains(t, dsn, "sslrootcert='"+cfg.DBSSLRootCert+"'")

		parsed, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		require.NotNil(t, parsed.ConnConfig.TLSConfig)
		assert.False(t, parsed.ConnConfig.TLSConfig.InsecureSkipVerify,
			"a configured CA must verify the server certificate")
		assert.Equal(t, cfg.DBHost, parsed.ConnConfig.TLSConfig.ServerName)
		assert.NotNil(t, parsed.ConnConfig.TLSConfig.RootCAs, "the custom CA must be trusted")
		assert.Empty(t, parsed.ConnConfig.Fallbacks)
	})

	t.Run("verify-full verifies the server certificate", func(t *testing.T) {
		cfg := baseCfg()
		cfg.DBSSLVerifyFull = true

		dsn := buildDBConnString(cfg)
		assert.Contains(t, dsn, "sslrootcert=''")

		parsed, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		require.NotNil(t, parsed.ConnConfig.TLSConfig)
		assert.False(t, parsed.ConnConfig.TLSConfig.InsecureSkipVerify,
			"verify-full connections must verify the server certificate")
		assert.Equal(t, cfg.DBHost, parsed.ConnConfig.TLSConfig.ServerName,
			"verify-full requires hostname verification")
		assert.Nil(t, parsed.ConnConfig.TLSConfig.RootCAs,
			"no CA means the system trust store")
		assert.Empty(t, parsed.ConnConfig.Fallbacks,
			"verify-full must leave no plaintext fallback")
	})

	t.Run("verify-full trusts a custom CA", func(t *testing.T) {
		cfg := baseCfg()
		cfg.DBSSLVerifyFull = true
		cfg.DBSSLRootCert = writeTestCA(t, "ca.crt")

		parsed, err := pgxpool.ParseConfig(buildDBConnString(cfg))
		require.NoError(t, err)
		require.NotNil(t, parsed.ConnConfig.TLSConfig)
		assert.False(t, parsed.ConnConfig.TLSConfig.InsecureSkipVerify)
		assert.Equal(t, cfg.DBHost, parsed.ConnConfig.TLSConfig.ServerName)
		assert.NotNil(t, parsed.ConnConfig.TLSConfig.RootCAs, "the custom CA must be trusted")
		assert.Empty(t, parsed.ConnConfig.Fallbacks)
	})

	t.Run("verify-full trusts a CA path containing spaces", func(t *testing.T) {
		cfg := baseCfg()
		cfg.DBSSLVerifyFull = true
		cfg.DBSSLRootCert = writeTestCA(t, "search ca.crt")

		dsn := buildDBConnString(cfg)
		assert.Contains(t, dsn, "sslrootcert='"+cfg.DBSSLRootCert+"'",
			"a path with spaces must be quoted to survive DSN parsing")

		parsed, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		require.NotNil(t, parsed.ConnConfig.TLSConfig)
		assert.False(t, parsed.ConnConfig.TLSConfig.InsecureSkipVerify)
		assert.NotNil(t, parsed.ConnConfig.TLSConfig.RootCAs, "the custom CA must be trusted")
	})

	// Verify that the CA path cannot override TLS connection parameters.
	t.Run("an injected parameter cannot weaken TLS", func(t *testing.T) {
		for _, injected := range []string{
			"/x sslmode=disable",
			"/x sslmode=prefer",
			"/x sslrootcert=/etc/passwd",
			`/x' sslmode=disable`,
		} {
			t.Run(injected, func(t *testing.T) {
				cfg := baseCfg()
				cfg.DBSSLVerifyFull = true
				cfg.DBSSLRootCert = injected

				parsed, err := pgxpool.ParseConfig(buildDBConnString(cfg))
				if err != nil {
					return // Fails closed: the whole value is treated as one path.
				}
				require.NotNil(t, parsed.ConnConfig.TLSConfig,
					"TLS must never be disabled by a configuration value")
				assert.False(t, parsed.ConnConfig.TLSConfig.InsecureSkipVerify,
					"verification must never be skipped")
				assert.Empty(t, parsed.ConnConfig.Fallbacks,
					"no plaintext fallback may be introduced")
			})
		}
	})

	t.Run("a missing CA file fails closed", func(t *testing.T) {
		cfg := baseCfg()
		cfg.DBSSLVerifyFull = true
		cfg.DBSSLRootCert = filepath.Join(t.TempDir(), "absent.crt")

		_, err := pgxpool.ParseConfig(buildDBConnString(cfg))
		assert.Error(t, err, "an unreadable CA must not fall back to the system trust store")
	})

	t.Run("an unparseable CA file fails closed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "bogus.crt")
		if err := os.WriteFile(path, []byte("not a certificate"), 0600); err != nil {
			t.Fatalf("writing file: %v", err)
		}
		cfg := baseCfg()
		cfg.DBSSLVerifyFull = true
		cfg.DBSSLRootCert = path

		_, err := pgxpool.ParseConfig(buildDBConnString(cfg))
		assert.Error(t, err, "an invalid CA must not fall back to the system trust store")
	})
}

func Test_buildDBConnString_omitsCredentials(t *testing.T) {
	cfg := &config.Config{
		DBHost: "pg.example.com", DBPort: 5432,
		DBName: "search", DBUser: "searchuser", DBPass: "s3cret pass",
	}

	dsn := buildDBConnString(cfg)
	assert.NotContains(t, dsn, cfg.DBPass, "the password must not appear in the DSN")
	assert.NotContains(t, dsn, "password=")
	assert.NotContains(t, dsn, "user=")
	assert.NotContains(t, dsn, "dbname=")
}

func Test_dbCredentials_preservedVerbatim(t *testing.T) {
	credentials := map[string]string{
		"embedded space":  "s3cret pass",
		"leading space":   " s3cret",
		"trailing space":  "s3cret ",
		"only whitespace": "   ",
		"tab and newline": "s3\tcret\npass",
		"single quote":    `s3'cret`,
		"backslash":       `s3\cret`,
		"equals sign":     "s3=cret",
		"url unsafe":      "p@ss/w%rd?#&+",
	}

	for name, password := range credentials {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{
				DBHost: "pg.example.com", DBPort: 5432,
				DBName: "search db", DBUser: "search user", DBPass: password,
			}

			// Both callers build their configuration from the same DSN.
			poolConfig, err := newPoolConfig(cfg)
			require.NoError(t, err)
			listenerConfig, err := newConnConfig(cfg)
			require.NoError(t, err)

			for path, connConfig := range map[string]*pgx.ConnConfig{
				"pool": poolConfig.ConnConfig, "listener": listenerConfig,
			} {
				t.Run(path, func(t *testing.T) {
					assert.Equal(t, cfg.DBPass, connConfig.Password, "the password must be unchanged")
					assert.Equal(t, cfg.DBUser, connConfig.User)
					assert.Equal(t, cfg.DBName, connConfig.Database)
					assert.Equal(t, cfg.DBHost, connConfig.Host, "credentials must not disturb the host")
					assert.Equal(t, uint16(cfg.DBPort), connConfig.Port)
					require.NotNil(t, connConfig.TLSConfig, "credentials must not disturb TLS")
				})
			}
		})
	}
}

// A bad CA path makes ParseConfig fail. The pool must not be used after that.
func Test_initializePool_invalidConfig(t *testing.T) {
	originalCfg, originalPool := config.Cfg, pool
	t.Cleanup(func() {
		config.Cfg = originalCfg
		pool = originalPool
	})

	config.Cfg = &config.Config{
		DBHost: "pg.example.com", DBPort: 5432, DBName: "search", DBUser: "u", DBPass: "p",
		DBSSLVerifyFull: true, DBSSLRootCert: filepath.Join(t.TempDir(), "absent.crt"),
	}
	pool = nil

	assert.NotPanics(t, func() { initializePool(t.Context()) })
	assert.Nil(t, pool)
}

func Test_verifyFullTLS_failsClosed(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		wantErr string
	}{
		{"unix socket host", "/var/run/postgresql", "Unix socket"},
		{"unix socket fallback", "pg.example.com,/var/run/postgresql", "fallback host 1"},
		{"unix socket first of many", "/var/run/postgresql,pg.example.com", "Unix socket"},
		{"empty host", "", "empty"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				DBHost: tc.host, DBPort: 5432, DBName: "search", DBUser: "u", DBPass: "p",
				DBSSLVerifyFull: true,
			}

			// Both the pool and the subscription listener must refuse it.
			_, poolErr := newPoolConfig(cfg)
			require.Error(t, poolErr, "the pool must not connect without verified TLS")
			assert.Contains(t, poolErr.Error(), tc.wantErr)

			_, connErr := newConnConfig(cfg)
			require.Error(t, connErr, "the listener must not connect without verified TLS")
			assert.Contains(t, connErr.Error(), tc.wantErr)
		})
	}
}

// A CA certificate alone must also trigger the fail-closed validation on both
// the pool and the subscription listener.
func Test_verifyFullTLS_failsClosedWithRootCertOnly(t *testing.T) {
	cfg := &config.Config{
		DBHost: "/var/run/postgresql", DBPort: 5432, DBName: "search", DBUser: "u", DBPass: "p",
		DBSSLRootCert: writeTestCA(t, "ca.crt"),
	}

	_, poolErr := newPoolConfig(cfg)
	require.Error(t, poolErr, "the pool must not connect without verified TLS")
	assert.Contains(t, poolErr.Error(), "Unix socket")

	_, connErr := newConnConfig(cfg)
	require.Error(t, connErr, "the listener must not connect without verified TLS")
	assert.Contains(t, connErr.Error(), "Unix socket")
}

// Every TCP host in a multi-host DB_HOST keeps hostname verification, so a
// valid list must still be accepted.
func Test_verifyFullTLS_allowsMultipleTCPHosts(t *testing.T) {
	cfg := &config.Config{
		DBHost: "a.example.com,b.example.com", DBPort: 5432,
		DBName: "search", DBUser: "u", DBPass: "p", DBSSLVerifyFull: true,
	}

	poolConfig, err := newPoolConfig(cfg)
	require.NoError(t, err)
	require.Len(t, poolConfig.ConnConfig.Fallbacks, 1)
	assert.Equal(t, "a.example.com", poolConfig.ConnConfig.TLSConfig.ServerName)
	assert.Equal(t, "b.example.com", poolConfig.ConnConfig.Fallbacks[0].TLSConfig.ServerName)
}

// The validator must reject a weakened configuration even if pgconn produced
// it, which the DSN alone cannot express.
func Test_validateTLSTarget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tlsConfig *tls.Config
		wantErr   string
	}{
		{"nil TLS configuration", nil, "no TLS configuration"},
		{"skipped verification", // #nosec G402
			&tls.Config{InsecureSkipVerify: true, ServerName: "pg.example.com"},
			"skip server certificate verification"},
		{"missing server name",
			&tls.Config{MinVersion: tls.VersionTLS12}, "unexpected TLS server name"},
		{"mismatched server name",
			&tls.Config{ServerName: "attacker.example.com", MinVersion: tls.VersionTLS12},
			"unexpected TLS server name"},
		{"verifying configuration is accepted",
			&tls.Config{ServerName: "pg.example.com", MinVersion: tls.VersionTLS12}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTLSTarget("pg.example.com", 5432, tc.tlsConfig)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// Ambient PGSSLROOTCERT must not override the configured trust settings.
func Test_verifyFullTLS_ignoresAmbientRootCert(t *testing.T) {
	t.Setenv("PGSSLROOTCERT", filepath.Join(t.TempDir(), "missing.crt"))

	cfg := &config.Config{
		DBHost: "pg.example.com", DBPort: 5432, DBName: "search", DBUser: "u", DBPass: "p",
		DBSSLVerifyFull: true,
	}

	poolConfig, err := newPoolConfig(cfg)
	require.NoError(t, err)
	assert.Nil(t, poolConfig.ConnConfig.TLSConfig.RootCAs,
		"PGSSLROOTCERT must not replace the system trust store")

	connConfig, err := newConnConfig(cfg)
	require.NoError(t, err)
	assert.Nil(t, connConfig.TLSConfig.RootCAs,
		"PGSSLROOTCERT must not replace the system trust store")

	// A configured CA is still honored.
	cfg.DBSSLRootCert = writeTestCA(t, "configured.crt")
	poolConfig, err = newPoolConfig(cfg)
	require.NoError(t, err)
	assert.NotNil(t, poolConfig.ConnConfig.TLSConfig.RootCAs,
		"DB_SSLROOTCERT must still be trusted")

	connConfig, err = newConnConfig(cfg)
	require.NoError(t, err)
	assert.NotNil(t, connConfig.TLSConfig.RootCAs,
		"DB_SSLROOTCERT must still be trusted by the listener")
}

// Without verify-full and without a CA, a Unix socket is still allowed: it is
// not covered by the verify-full requirement.
func Test_defaultTLS_allowsUnixSocket(t *testing.T) {
	cfg := &config.Config{
		DBHost: "/var/run/postgresql", DBPort: 5432, DBName: "search", DBUser: "u", DBPass: "p",
	}

	_, err := newPoolConfig(cfg)
	assert.NoError(t, err, "default TLS configuration still allows Unix sockets")
}
