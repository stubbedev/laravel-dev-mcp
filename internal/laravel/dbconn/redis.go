package dbconn

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/resp"
)

// Settings of a redis connection and the schemes it may connect over, as
// laravel/framework 12.x's connectors read them.
const (
	keyScheme       = "scheme"
	keyURL          = "url"
	keyPath         = "path"
	keyContext      = "context"
	schemeTCP       = "tcp"
	schemeTLS       = "tls"
	schemeUnix      = "unix"
	schemeSeparator = "://"
	stockRedisPort  = "6379"
	plainOnly       = "laraveld connects over plain tcp or a unix socket only"
)

// urlSchemeDrivers are the drivers ConfigurationUrlParser names for the
// redis url schemes; any other scheme is its own driver.
//
//nolint:gochecknoglobals // a lookup table, as ConfigurationUrlParser keeps it
var urlSchemeDrivers = map[string]string{"redis": schemeTCP, "rediss": schemeTLS}

// Redis is a named redis connection as Laravel's RedisManager resolves it:
// the store its keys live in and the prefix its client puts in front of every
// key. The caller owns Store and must Close it.
type Redis struct {
	Store  resp.Store
	Prefix string
}

// OpenRedis resolves a named redis connection as Laravel's RedisManager
// does: database.redis.<name> is one server, else
// database.redis.clusters.<name> a Redis Cluster, else the REDIS_* env vars
// name one server, as Laravel's stock config reads them. A connection's url
// is parsed into its settings, as ConfigurationUrlParser does. The store is
// not connected yet. A config laraveld cannot connect with, such as one over
// tls, fails with an error wrapping ErrRedisConfig.
func OpenRedis(proj *laravel.Project, connection string) (Redis, error) {
	client := proj.ConfigStringOr(redisClientKey, clientPhpRedis)
	options := proj.ConfigMap(redisOptionsKey)

	value, configured, err := optionalConfig(proj, redisConfigKey+connection)
	if err != nil {
		return Redis{}, fmt.Errorf("redis connection %q: %w", connection, err)
	}

	if configured {
		return openServer(client, options, value)
	}

	cluster, found, err := clusterConfig(proj, connection)
	if err != nil {
		return Redis{}, fmt.Errorf("redis cluster %q: %w", connection, err)
	}

	if !found {
		return openServer(client, options, stockRedisSettings(proj))
	}

	seeds, err := cluster.seeds(client)
	if err != nil {
		return Redis{}, fmt.Errorf("redis cluster %q: %w", connection, err)
	}

	return Redis{
		Store:  resp.NewCluster(seeds),
		Prefix: clientPrefix(client, cluster.options[laravel.PrefixKey]),
	}, nil
}

// optionalConfig is the value of a config key that is set and not null, as
// isset() reads it; an app without the config file has none.
func optionalConfig(proj *laravel.Project, key string) (any, bool, error) {
	value, err := proj.Config(key)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", key, err)
	}

	return value.Value, value.Found && value.Value != nil, nil
}

// stockRedisSettings are the settings of Laravel's stock default redis
// connection, read from the REDIS_* env vars.
func stockRedisSettings(proj *laravel.Project) map[string]any {
	return map[string]any{
		keyURL:          proj.EnvOr("REDIS_URL", ""),
		laravel.HostKey: proj.Env("REDIS_HOST", stockHost),
		keyUsername:     proj.EnvOr("REDIS_USERNAME", ""),
		keyPassword:     proj.EnvOr("REDIS_PASSWORD", ""),
		laravel.PortKey: proj.Env("REDIS_PORT", stockRedisPort),
		keyDatabase:     proj.Env("REDIS_DB", "0"),
	}
}

func openServer(client string, options map[string]any, value any) (Redis, error) {
	settings, err := parseRedisConfig(value)
	if err != nil {
		return Redis{}, err
	}

	prefix, err := serverPrefix(client, options, settings)
	if err != nil {
		return Redis{}, err
	}

	target, err := redisTarget(client, settings)
	if err != nil {
		return Redis{}, err
	}

	return Redis{Store: resp.NewStandalone(target), Prefix: prefix}, nil
}

// parseRedisConfig is one server's settings as RedisManager hands them to its
// connector: the config, which may be a url alone, with the parts of its url
// merged over it, and a tcp or tls driver, as the url's scheme names one, as
// its scheme.
func parseRedisConfig(value any) (map[string]any, error) {
	var settings map[string]any

	switch config := value.(type) {
	case string:
		settings = map[string]any{keyURL: config}
	case map[string]any:
		settings = maps.Clone(config)
	default:
		return nil, fmt.Errorf("%w: %v is neither an array nor a url", ErrRedisConfig, value)
	}

	raw := laravel.ScalarString(settings[keyURL])
	delete(settings, keyURL)

	if raw != "" {
		parsed, err := urlSettings(raw)
		if err != nil {
			return nil, err
		}

		maps.Copy(settings, parsed)
	}

	if driver := strings.ToLower(laravel.ScalarString(settings[laravel.DriverKey])); driver == schemeTCP ||
		driver == schemeTLS {
		settings[keyScheme] = driver
	}

	delete(settings, laravel.DriverKey)

	return settings, nil
}

// urlSettings are the settings a connection url names, as
// ConfigurationUrlParser reads them: its scheme as the driver, its host,
// port, user, password and path as the database, and its query.
func urlSettings(raw string) (map[string]any, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		if urlErr, isURLErr := errors.AsType[*url.Error](err); isURLErr {
			err = urlErr.Err
		}

		return nil, fmt.Errorf("%w: the url is malformed: %w", ErrRedisConfig, err)
	}

	settings := map[string]any{}

	for key, values := range parsed.Query() {
		settings[key] = values[len(values)-1]
	}

	if parsed.Scheme != "" {
		settings[laravel.DriverKey] = cmp.Or(urlSchemeDrivers[parsed.Scheme], parsed.Scheme)
	}

	if database := strings.TrimPrefix(parsed.Path, "/"); database != "" {
		settings[keyDatabase] = database
	}

	if host := parsed.Hostname(); host != "" {
		settings[laravel.HostKey] = host
	}

	if port := parsed.Port(); port != "" {
		settings[laravel.PortKey] = port
	}

	if parsed.User != nil {
		settings[keyUsername] = parsed.User.Username()

		if password, set := parsed.User.Password(); set {
			settings[keyPassword] = password
		}
	}

	return settings, nil
}

// redisTarget is the server one connection's parsed settings name.
func redisTarget(client string, settings map[string]any) (resp.Target, error) {
	network, addr, err := redisEndpoint(client, settings)
	if err != nil {
		return resp.Target{}, err
	}

	rawDB := cmp.Or(laravel.ScalarString(settings[keyDatabase]), "0")

	dbIndex, err := strconv.Atoi(rawDB)
	if err != nil {
		return resp.Target{}, fmt.Errorf("%w: database %q is not a number", ErrRedisConfig, rawDB)
	}

	auth := credentials(laravel.ScalarString(settings[keyUsername]), settings[keyPassword])

	return resp.Target{Network: network, Addr: addr, Username: auth.username, Password: auth.password, DB: dbIndex}, nil
}

// redisEndpoint is where a server's settings say to connect: over tcp to
// host and port, by default those of a local server, or to a unix socket,
// named by path as Predis reads it, or by a host that is a path as PhpRedis
// reads it. A scheme may also lead the host, as tls:// does. Every other
// scheme, and a PhpRedis stream context, which makes PhpRedis connect over
// tls, fails with ErrRedisConfig.
func redisEndpoint(client string, settings map[string]any) (resp.Network, string, error) {
	parsed := schemeAndHost(settings)
	scheme, host := parsed.scheme, parsed.host

	if scheme == "" && client == clientPhpRedis && settings[keyContext] != nil {
		return "", "", fmt.Errorf("%w: a stream context makes phpredis connect over tls; %s",
			ErrRedisConfig, plainOnly)
	}

	switch {
	case scheme == schemeUnix:
		path, err := socketPath(settings, host)

		return resp.NetworkUnix, path, err
	case scheme != "" && scheme != schemeTCP:
		return "", "", fmt.Errorf("%w: scheme %q; %s", ErrRedisConfig, scheme, plainOnly)
	case strings.HasPrefix(host, "/"):
		return resp.NetworkUnix, host, nil
	default:
		port := cmp.Or(laravel.ScalarString(settings[laravel.PortKey]), stockRedisPort)

		return resp.NetworkTCP, net.JoinHostPort(cmp.Or(host, stockHost), port), nil
	}
}

// socketPath is the unix socket a connection's path names, else its host
// when that is a path.
func socketPath(settings map[string]any, host string) (string, error) {
	if path := laravel.ScalarString(settings[keyPath]); path != "" {
		return path, nil
	}

	if strings.HasPrefix(host, "/") {
		return host, nil
	}

	return "", fmt.Errorf("%w: a unix socket needs a %s", ErrRedisConfig, keyPath)
}

// schemedHost is the scheme a server's settings name, lower-cased, and its
// host without the scheme that may lead it.
type schemedHost struct {
	scheme string
	host   string
}

func schemeAndHost(settings map[string]any) schemedHost {
	scheme := strings.ToLower(laravel.ScalarString(settings[keyScheme]))
	host := laravel.ScalarString(settings[laravel.HostKey])

	hostScheme, rest, found := strings.Cut(host, schemeSeparator)
	if !found {
		return schemedHost{scheme: scheme, host: host}
	}

	return schemedHost{scheme: cmp.Or(scheme, strings.ToLower(hostScheme)), host: rest}
}

// credentials are the username and password a connection authenticates
// with: a password option may be a [username, password] pair, as PhpRedis
// takes it.
func credentials(username string, password any) credential {
	if pair, isPair := password.([]any); isPair && len(pair) == credentialPair {
		return credential{username: laravel.ScalarString(pair[0]), password: laravel.ScalarString(pair[1])}
	}

	return credential{username: username, password: laravel.ScalarString(password)}
}

// credential is a username, empty for the default user, and its password.
type credential struct {
	username string
	password string
}

// serverPrefix is the prefix of one server's connection, as PhpRedis's and
// Predis's connectors merge it: database.redis.options, then the
// connection's own options, then its prefix when that is not null.
func serverPrefix(client string, options, settings map[string]any) (string, error) {
	own, err := optionalMap(settings[optionsKey], optionsKey)
	if err != nil {
		return "", err
	}

	merged := maps.Clone(options)
	if merged == nil {
		merged = map[string]any{}
	}

	maps.Copy(merged, own)

	if prefix := settings[laravel.PrefixKey]; prefix != nil {
		merged[laravel.PrefixKey] = prefix
	}

	return clientPrefix(client, merged[laravel.PrefixKey]), nil
}

// clientPrefix is the key prefix client puts in front of every key for the
// prefix option it is given: PhpRedis sets one only when the option is not
// empty(), so not for "0", and Predis whenever it is set, as a string.
func clientPrefix(client string, prefix any) string {
	if client == clientPhpRedis && !laravel.PHPTruthy(prefix) {
		return ""
	}

	return laravel.PHPString(prefix)
}
