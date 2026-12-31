package engine

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/Samibgh/ecluse/internal/config"
)

var extensions = []string{"unity_catalog", "delta", "azure", "httpfs"}

// quoteLit renders s as a SQL string literal.
func quoteLit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// quoteIdent renders s as a SQL identifier.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// loadExtensions points DuckDB at the offline extension directory and LOADs
// the extensions Écluse needs. Autoinstall is off: nothing is downloaded.
func loadExtensions(ctx context.Context, conn *sql.Conn, dir string) error {
	stmts := []string{
		"SET autoinstall_known_extensions=false",
		"SET autoload_known_extensions=false",
		"SET extension_directory=" + quoteLit(dir),
	}
	for _, x := range extensions {
		stmts = append(stmts, "LOAD "+x)
	}
	return execAll(ctx, conn, stmts)
}

// InstallExtensions installs the extensions into dir (image build time,
// network required).
func InstallExtensions(ctx context.Context, dir string) error {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stmts := []string{"SET extension_directory=" + quoteLit(dir)}
	for _, x := range extensions {
		stmts = append(stmts, "INSTALL "+x)
	}
	return execAll(ctx, conn, stmts)
}

func execAll(ctx context.Context, conn *sql.Conn, stmts []string) error {
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("%s: %w", firstWord(s), err)
		}
	}
	return nil
}

// firstWord keeps statement text (which may embed secrets) out of errors.
func firstWord(s string) string {
	if i := strings.IndexAny(s, " ="); i > 0 {
		return s[:i]
	}
	return s
}

// attachSource creates the named secrets, attaches the catalog read-only with
// token and runs a control query: ATTACH is lazy, the query is what fails
// when the catalog is unreachable. The Unity extension copies the token at
// ATTACH, and attaching again in the same database breaks the catalog while
// queries run: a new token always means a new generation.
func attachSource(secret SecretFunc) func(context.Context, *sql.Conn, config.SourceConfig, string) error {
	return func(ctx context.Context, conn *sql.Conn, s config.SourceConfig, token string) error {
		ucSecret := quoteIdent("uc_" + s.Name)
		stmts := []string{fmt.Sprintf("CREATE OR REPLACE SECRET %s (TYPE unity_catalog, TOKEN %s, ENDPOINT %s)",
			ucSecret, quoteLit(token), quoteLit(s.Endpoint))}

		az, err := azureSecret(secret, s)
		if err != nil {
			return err
		}
		if az != "" {
			stmts = append(stmts, az)
		}
		stmts = append(stmts,
			fmt.Sprintf("ATTACH %s AS %s (TYPE unity_catalog, SECRET %s, READ_ONLY)",
				quoteLit(s.Catalog), quoteIdent(s.Name), ucSecret))
		if err := execAll(ctx, conn, stmts); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx,
			"SELECT database_name, schema_name, table_name FROM duckdb_tables() WHERE database_name = "+quoteLit(s.Name))
		if err != nil {
			return fmt.Errorf("control query: %w", err)
		}
		for rows.Next() {
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return fmt.Errorf("control query: %w", err)
		}
		return nil
	}
}

// azureSecret returns the CREATE SECRET statement for the source's Azure
// credentials, or "" when none are configured.
func azureSecret(secret SecretFunc, s config.SourceConfig) (string, error) {
	a := s.Azure
	name := quoteIdent("az_" + s.Name)
	switch {
	case a.ConnectionStringEnv != "":
		cs, err := secret(a.ConnectionStringEnv)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("CREATE OR REPLACE SECRET %s (TYPE azure, CONNECTION_STRING %s)", name, quoteLit(cs)), nil
	case a.TenantIDEnv != "":
		vals := make([]string, 3)
		for i, env := range []string{a.TenantIDEnv, a.ClientIDEnv, a.ClientSecretEnv} {
			v, err := secret(env)
			if err != nil {
				return "", err
			}
			vals[i] = quoteLit(v)
		}
		return fmt.Sprintf("CREATE OR REPLACE SECRET %s (TYPE azure, PROVIDER service_principal, TENANT_ID %s, CLIENT_ID %s, CLIENT_SECRET %s, ACCOUNT_NAME %s)",
			name, vals[0], vals[1], vals[2], quoteLit(a.AccountName)), nil
	}
	return "", nil
}

// secretEnvNames lists every environment variable a source's attach reads.
func secretEnvNames(s config.SourceConfig) []string {
	return []string{s.TokenEnv, s.OAuth.ClientIDEnv, s.OAuth.ClientSecretEnv, s.Azure.ConnectionStringEnv, s.Azure.TenantIDEnv, s.Azure.ClientIDEnv, s.Azure.ClientSecretEnv}
}

// allowedDirs lists the locations DuckDB may reach once locked: each source's
// endpoint and allowed prefixes, all with a trailing slash so that a prefix
// like ".../data" cannot also match ".../data2".
func allowedDirs(sources []config.SourceConfig) ([]string, error) {
	var dirs []string
	for _, s := range sources {
		if s.Endpoint == "" {
			return nil, fmt.Errorf("source %q: empty endpoint refused in allowed_directories", s.Name)
		}
		dirs = append(dirs, withTrailingSlash(s.Endpoint))
		for _, p := range s.AllowedPrefixes {
			if p == "" {
				return nil, fmt.Errorf("source %q: empty allowed prefix refused", s.Name)
			}
			dirs = append(dirs, withTrailingSlash(p))
		}
	}
	return dirs, nil
}

// lockdown applies the database-wide sandbox once. allowed_directories must
// precede enable_external_access=false; lock_configuration comes last.
func lockdown(ctx context.Context, conn *sql.Conn, cfg config.EngineConfig, sources []config.SourceConfig) error {
	dirs, err := allowedDirs(sources)
	if err != nil {
		return err
	}
	quoted := make([]string, len(dirs))
	for i, d := range dirs {
		quoted[i] = quoteLit(d)
	}
	// Settings that external-access lockdown would freeze (temp_directory)
	// come first; allowed_directories must precede enable_external_access.
	var stmts []string
	if cfg.TempDir != "" {
		stmts = append(stmts, "SET temp_directory="+quoteLit(cfg.TempDir))
	}
	if cfg.MaxTempSize != "" {
		stmts = append(stmts, "SET max_temp_directory_size="+quoteLit(cfg.MaxTempSize))
	}
	stmts = append(stmts,
		"SET allowed_directories=["+strings.Join(quoted, ", ")+"]",
		"SET enable_external_access=false",
		"SET allow_community_extensions=false",
		"SET autoinstall_known_extensions=false",
		"SET autoload_known_extensions=false",
	)
	if cfg.MemoryLimit != "" {
		stmts = append(stmts, "SET memory_limit="+quoteLit(cfg.MemoryLimit))
	}
	if cfg.Threads > 0 {
		stmts = append(stmts, "SET threads="+strconv.Itoa(cfg.Threads))
	}
	stmts = append(stmts, "SET lock_configuration=true")
	return execAll(ctx, conn, stmts)
}

func withTrailingSlash(s string) string {
	if strings.HasSuffix(s, "/") {
		return s
	}
	return s + "/"
}
