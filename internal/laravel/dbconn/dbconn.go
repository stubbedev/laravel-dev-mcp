// Package dbconn opens a Laravel app's database and Redis connections from its
// config/database.php, falling back to the .env variables Laravel's stock
// config reads.
package dbconn

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	// Registered with database/sql for the connections Open hands out.
	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	_ "modernc.org/sqlite"             // registers the "sqlite" database/sql driver

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/resp"
)

// Driver is a normalized database driver name, as Laravel's config spells it.
type Driver string

// The drivers Open supports.
const (
	MySQL  Driver = "mysql"
	PgSQL  Driver = "pgsql"
	SQLite Driver = "sqlite"
)

var (
	errDBNameMissing       = errors.New("database name not configured (config/database.php or DB_DATABASE)")
	errDBUnsupportedDriver = errors.New("unsupported database driver")
)

// sqliteDirPerm is the mode of a database directory Open has to create:
// owner and group only, since it holds the app's data.
const sqliteDirPerm = 0o750

// sqliteDir and sqliteFile are where Laravel's stock config keeps the SQLite
// database, relative to the app root.
const (
	sqliteDir  = "database"
	sqliteFile = "database.sqlite"
)

// stockHost is where Laravel's stock config points when DB_HOST or
// REDIS_HOST is unset.
const stockHost = "127.0.0.1"

// Keys of config('database') this package reads.
const (
	defaultConnectionKey = "database.default"
	connectionsKey       = "database.connections."
	redisConfigKey       = "database.redis."
	redisPrefixKey       = redisConfigKey + "options.prefix"
)

// Connection settings keys in config/database.php.
const (
	keyHost     = "host"
	keyPort     = "port"
	keyDatabase = "database"
	keyUsername = "username"
	keyPassword = "password"
)

// DB is an open handle on one of the app's databases. The caller owns it and
// must Close it.
type DB struct {
	*sql.DB

	Driver Driver
	// Schema is the schema name used for introspection.
	Schema string
	// Prefix is the connection's table prefix; empty when it has none.
	Prefix string
}

// Open opens a named database connection, or the default one when connection
// is empty. Settings come from config/database.php (fully parsed,
// env-resolved); when that can't be read they come from the DB_* .env
// variables.
func Open(ctx context.Context, proj *laravel.Project, connection string) (*DB, error) {
	settings := resolveSettings(ctx, proj, connection)
	driver := normalizeDriver(laravel.ScalarString(settings[laravel.DriverKey]))

	var (
		sqlDB  *sql.DB
		schema string
		err    error
	)

	switch driver {
	case MySQL:
		sqlDB, schema, err = openMySQL(settings)
	case PgSQL:
		sqlDB, schema, err = openPgSQL(settings)
	case SQLite:
		sqlDB, schema, err = openSQLite(proj, settings)
	default:
		return nil, fmt.Errorf(
			"%w %q (supported: mysql, mariadb, pgsql, sqlite)",
			errDBUnsupportedDriver,
			driver,
		)
	}

	if err != nil {
		return nil, err
	}

	return &DB{
		DB:     sqlDB,
		Driver: driver,
		Schema: schema,
		Prefix: laravel.ScalarString(settings[laravel.PrefixKey]),
	}, nil
}

// OpenPinged opens a connection like Open and verifies it is reachable. On any
// failure the handle is closed and a descriptive error returned.
func OpenPinged(ctx context.Context, proj *laravel.Project, connection string) (*DB, error) {
	handle, err := Open(ctx, proj, connection)
	if err != nil {
		return nil, err
	}

	err = handle.PingContext(ctx)
	if err != nil {
		_ = handle.Close()

		return nil, fmt.Errorf("could not connect to database: %w", err)
	}

	return handle, nil
}

// openMySQL opens a MySQL/MariaDB connection; the schema is the database name.
func openMySQL(settings map[string]any) (*sql.DB, string, error) {
	name := laravel.ScalarString(settings[keyDatabase])
	if name == "" {
		return nil, "", errDBNameMissing
	}

	host := cmp.Or(laravel.ScalarString(settings[keyHost]), stockHost)
	port := cmp.Or(laravel.ScalarString(settings[keyPort]), "3306")
	mysqlCfg := mysql.NewConfig()
	mysqlCfg.User = laravel.ScalarString(settings[keyUsername])
	mysqlCfg.Passwd = laravel.ScalarString(settings[keyPassword])
	mysqlCfg.Net = "tcp"
	mysqlCfg.Addr = net.JoinHostPort(host, port)
	mysqlCfg.DBName = name
	mysqlCfg.ParseTime = true

	sqlDB, err := sql.Open(string(MySQL), mysqlCfg.FormatDSN())
	if err != nil {
		return nil, "", fmt.Errorf("open mysql connection: %w", err)
	}

	return sqlDB, name, nil
}

// openPgSQL opens a Postgres connection; the schema is the search_path.
func openPgSQL(settings map[string]any) (*sql.DB, string, error) {
	name := laravel.ScalarString(settings[keyDatabase])
	if name == "" {
		return nil, "", errDBNameMissing
	}

	host := cmp.Or(laravel.ScalarString(settings[keyHost]), stockHost)
	port := cmp.Or(laravel.ScalarString(settings[keyPort]), "5432")
	ssl := cmp.Or(laravel.ScalarString(settings["sslmode"]), "prefer")
	schema := cmp.Or(laravel.ScalarString(settings["search_path"]), "public")

	var dsn url.URL

	dsn.Scheme = "postgres"
	dsn.User = url.UserPassword(
		laravel.ScalarString(settings[keyUsername]),
		laravel.ScalarString(settings[keyPassword]),
	)
	dsn.Host = net.JoinHostPort(host, port)
	dsn.Path = "/" + name
	dsn.RawQuery = url.Values{"sslmode": {ssl}}.Encode()

	sqlDB, err := sql.Open("pgx", dsn.String())
	if err != nil {
		return nil, "", fmt.Errorf("open pgsql connection: %w", err)
	}

	return sqlDB, schema, nil
}

// openSQLite opens the app's SQLite file, creating its directory if needed.
func openSQLite(proj *laravel.Project, settings map[string]any) (*sql.DB, string, error) {
	path := laravel.ScalarString(settings[keyDatabase])
	if path == "" || path == ":memory:" {
		path = proj.Path(sqliteDir, sqliteFile)
	} else if !filepath.IsAbs(path) {
		path = proj.Path(path)
	}

	err := os.MkdirAll(filepath.Dir(path), sqliteDirPerm)
	if err != nil {
		return nil, "", fmt.Errorf("create sqlite database directory: %w", err)
	}

	sqlDB, err := sql.Open(string(SQLite), path)
	if err != nil {
		return nil, "", fmt.Errorf("open sqlite database: %w", err)
	}

	return sqlDB, "main", nil
}

// settingsFromConfig looks up one connection's settings in
// config/database.php, falling back to a PHP eval for connections defined via
// spreads or dynamic code.
func settingsFromConfig(ctx context.Context, proj *laravel.Project, connection string) (map[string]any, bool) {
	defaultConn, _ := proj.LookupConfigString(defaultConnectionKey)

	conn := cmp.Or(connection, defaultConn)
	if conn == "" {
		return nil, false
	}

	if static, _ := proj.Config(connectionsKey + conn); static.Found {
		if m, ok := static.Value.(map[string]any); ok {
			return m, true
		}
	}

	viaPHP, err := proj.ConfigViaPHP(ctx, connectionsKey+conn)
	if err != nil || !viaPHP.Found {
		return nil, false
	}

	m, ok := viaPHP.Value.(map[string]any)

	return m, ok
}

// resolveSettings returns the settings for one connection, preferring
// config/database.php and falling back to EnvSettings.
func resolveSettings(ctx context.Context, proj *laravel.Project, connection string) map[string]any {
	if settings, ok := settingsFromConfig(ctx, proj, connection); ok {
		return settings
	}

	return EnvSettings(proj, connection)
}

// EnvSettings synthesizes a connection's settings from the DB_* .env
// variables, as Laravel's stock config/database.php does. An empty connection
// means DB_CONNECTION, else mysql.
func EnvSettings(proj *laravel.Project, connection string) map[string]any {
	conn := connection
	if conn == "" {
		conn = proj.EnvOr("DB_CONNECTION", string(MySQL))
	}

	return map[string]any{
		laravel.DriverKey: conn,
		keyHost:           proj.EnvOr("DB_HOST", ""),
		keyPort:           proj.EnvOr("DB_PORT", ""),
		keyDatabase:       proj.EnvOr("DB_DATABASE", ""),
		keyUsername:       proj.EnvOr("DB_USERNAME", ""),
		keyPassword:       proj.EnvOr("DB_PASSWORD", ""),
	}
}

// RedisPrefix is the prefix Laravel's redis client puts in front of every
// key: config('database.redis.options.prefix'), empty when unset.
func RedisPrefix(proj *laravel.Project) string {
	prefix, _ := proj.LookupConfigString(redisPrefixKey)

	return prefix
}

// RedisTarget returns the connection target for a named redis connection from
// config/database.php, falling back to the REDIS_* env vars.
func RedisTarget(proj *laravel.Project, connection string) resp.Target {
	settings := proj.ConfigMap(redisConfigKey + connection)
	host := cmp.Or(laravel.ScalarString(settings[keyHost]), proj.Env("REDIS_HOST", stockHost))
	port := cmp.Or(laravel.ScalarString(settings[keyPort]), proj.Env("REDIS_PORT", "6379"))
	dbIndex, _ := strconv.Atoi(cmp.Or(laravel.ScalarString(settings[keyDatabase]), proj.Env("REDIS_DB", "0")))

	return resp.Target{
		Addr:     net.JoinHostPort(host, port),
		Username: cmp.Or(laravel.ScalarString(settings[keyUsername]), proj.Env("REDIS_USERNAME", "")),
		Password: cmp.Or(laravel.ScalarString(settings[keyPassword]), proj.Env("REDIS_PASSWORD", "")),
		DB:       dbIndex,
	}
}

func normalizeDriver(name string) Driver {
	switch name {
	case string(MySQL), "mariadb":
		return MySQL
	case string(PgSQL), "postgres", "postgresql":
		return PgSQL
	case string(SQLite), "sqlite3":
		return SQLite
	default:
		return Driver(name)
	}
}

// QuoteIdent quotes a SQL identifier for the driver: MySQL uses backticks
// (ANSI_QUOTES off), everything else the standard double quotes.
func (d Driver) QuoteIdent(s string) string {
	if d == MySQL {
		return "`" + strings.ReplaceAll(s, "`", "``") + "`"
	}

	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// Placeholders is a list of n `?` placeholders for an IN clause, for Rebind
// to convert. n must be at least one, as `IN ()` is not valid SQL.
func Placeholders(n int) string {
	return strings.Repeat("?, ", n-1) + "?"
}

// Rebind converts `?` placeholders to the driver's parameter style: mysql and
// sqlite use `?`, pgsql uses `$1`, `$2`, ….
func (d Driver) Rebind(query string) string {
	if d != PgSQL {
		return query
	}

	parts := strings.Split(query, "?")

	var out strings.Builder

	out.WriteString(parts[0])

	for idx, part := range parts[1:] {
		out.WriteByte('$')
		out.WriteString(strconv.Itoa(idx + 1))
		out.WriteString(part)
	}

	return out.String()
}
