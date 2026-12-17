// Package laravel models a local Laravel application: its environment files,
// config, composer.lock and artisan, read without booting PHP where possible.
package laravel

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultPHPBin is the php executable artisan runs under when Options.PHP is
// empty.
const DefaultPHPBin = "php"

// DotEnv is the app's own environment file.
const DotEnv = ".env"

// EnvExample is the template of DotEnv an app commits.
const EnvExample = DotEnv + ".example"

// ComposerLockFile is the app's composer lock file.
const ComposerLockFile = "composer.lock"

// SpecificEnvFile is the env file Laravel loads instead of DotEnv for the
// environment envName, when it exists.
func SpecificEnvFile(envName string) string { return DotEnv + "." + envName }

// appEnvKey is the variable that names the app's environment.
const appEnvKey = "APP_ENV"

// testingEnv is the environment phpunit.xml's <env> entries apply to.
const testingEnv = "testing"

// ArtisanFile is the entrypoint whose presence marks a Laravel app root.
const ArtisanFile = "artisan"

// ArtisanCommand is the argv that runs artisan with args under php, relative
// to the app root.
func ArtisanCommand(php []string, args ...string) []string {
	return slices.Concat(php, []string{ArtisanFile}, args)
}

// Options configures a Project.
type Options struct {
	// EnvName selects the environment that resolves env and config, as
	// artisan's --env does: .env.<name> is read instead of .env when it
	// exists, and for "testing" phpunit.xml's <env> entries overlay it. Empty,
	// or a name without its file, reads the file the process's APP_ENV
	// selects the same way, else .env.
	EnvName string
	// PHP is the command artisan runs under, such as php or
	// frankenphp php-cli; empty means DefaultPHPBin.
	PHP []string
	// Cache holds parsed project files across Projects; nil gives the
	// Project a cache of its own.
	Cache *Cache
	// ProcessEnv reads the process environment, with the shape of
	// os.LookupEnv. A variable it sets wins over the dotenv files, even when
	// empty, as in Laravel's env(); nil reads no process environment.
	ProcessEnv func(string) (string, bool)
}

// Project is a Laravel application root and the environment Laravel loads for
// it, read once by New. composer.lock and config/*.php are read through its
// Cache, keyed by absolute path, so Projects on different roots never share
// data and an edited file is re-read. A Project is immutable and safe for
// concurrent use.
type Project struct {
	root    string
	php     []string
	cache   *Cache
	envFile string
	env     environment
}

// New returns the Project for the app rooted at root, with the environment
// Laravel loads for opts.EnvName. An env file phpdotenv rejects, which fails
// Laravel's boot, or for "testing" a phpunit.xml that cannot be parsed, is an
// error wrapping ErrInvalidEnvFile.
func New(root string, opts Options) (*Project, error) {
	php := opts.PHP
	if len(php) == 0 {
		php = []string{DefaultPHPBin}
	}

	cache := opts.Cache
	if cache == nil {
		cache = NewCache()
	}

	processEnv := opts.ProcessEnv
	if processEnv == nil {
		processEnv = noProcessEnv
	}

	project := &Project{
		root:    root,
		php:     php,
		cache:   cache,
		envFile: SelectEnvFile(root, opts.EnvName, processEnv),
		env:     environment{process: processEnv, files: nil},
	}

	files, err := project.envFiles(opts.EnvName)
	if err != nil {
		return nil, err
	}

	project.env.files = files

	return project, nil
}

// noProcessEnv is a process environment that sets nothing.
func noProcessEnv(string) (string, bool) { return "", false }

// ErrNoRoot reports that no directory up to the filesystem root holds an
// artisan file.
var ErrNoRoot = errors.New("no Laravel app (artisan file) found")

// FindRoot returns the nearest directory at or above dir that is a Laravel app
// root, as an absolute path.
func FindRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("find Laravel root from %s: %w", dir, err)
	}

	for cur := abs; ; {
		if IsRoot(cur) {
			return cur, nil
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("%w in %s or any parent", ErrNoRoot, abs)
		}

		cur = parent
	}
}

// IsRoot reports whether dir contains the artisan entrypoint.
func IsRoot(dir string) bool {
	if dir == "" {
		return false
	}

	return isFile(filepath.Join(dir, ArtisanFile))
}

// isFile reports whether path is a file other than a directory, as PHP's
// is_file does.
func isFile(path string) bool {
	info, err := os.Stat(path)

	return err == nil && !info.IsDir()
}

// Root is the absolute filesystem path of the app.
func (p *Project) Root() string { return p.root }

// EnvFileName is the env file Laravel loads for the Project's environment,
// as SelectEnvFile chose it, relative to the app root.
func (p *Project) EnvFileName() string { return p.envFile }

// Path joins rel onto the app root.
func (p *Project) Path(rel ...string) string {
	return filepath.Join(slices.Concat([]string{p.root}, rel)...)
}

// LookupEnv returns the variable key as Laravel's env() resolves it, the
// process environment first, then the project's env files, rendered by
// ScalarString, and whether it is set. An empty value is set, and so is null,
// which renders empty, since env() returns null rather than its default.
func (p *Project) LookupEnv(key string) (string, bool) {
	value, found := lookupEnv(p.env, key)

	return ScalarString(value), found
}

// EnvOr is env($key, $default) as a string: LookupEnv's value, or def when
// the variable is not set. An empty value is kept.
func (p *Project) EnvOr(key, def string) string {
	if value, found := p.LookupEnv(key); found {
		return value
	}

	return def
}

// Env is LookupEnv's value, or def when it is unset or empty, as
// env($key) ?: $default resolves a string; only for keys Laravel reads with
// ?: or empty().
func (p *Project) Env(key, def string) string {
	return cmp.Or(p.EnvOr(key, ""), def)
}

// ErrInvalidEnvFile reports an env file phpdotenv rejects, as Laravel reports
// that the environment file is invalid and does not boot, or a phpunit.xml
// whose <env> entries cannot be read for the testing environment.
var ErrInvalidEnvFile = errors.New("invalid env file")

// EnvFile reads one dotenv file of the app as Laravel loads it, its ${NAME}
// references resolved against the process environment first. A missing
// file is an empty map; one phpdotenv rejects is an error wrapping
// ErrInvalidEnvFile that names the file, the line and the reason.
func (p *Project) EnvFile(name string) (map[string]string, error) {
	entries, err := loadCached(p.cache, p.Path(name), parseDotEnv)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return map[string]string{}, nil
	case errors.Is(err, ErrInvalidEnvFile):
		return nil, fmt.Errorf("%s: %w", p.Path(name), err)
	case err != nil:
		return nil, err
	}

	return loadDotEnv(entries, p.env.process), nil
}

// phpunitDoc is the slice of phpunit.xml that carries env overrides.
type phpunitDoc struct {
	Php phpunitPHP `xml:"php"`
}

type phpunitPHP struct {
	Env []phpunitEnvVar `xml:"env"`
}

type phpunitEnvVar struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

func parsePhpunitEnv(raw []byte) (map[string]string, error) {
	var doc phpunitDoc

	err := xml.Unmarshal(raw, &doc)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEnvFile, err)
	}

	out := make(map[string]string, len(doc.Php.Env))
	for _, e := range doc.Php.Env {
		out[e.Name] = e.Value
	}

	return out, nil
}

// ComposerPackage is one installed package as composer.lock records it.
type ComposerPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ComposerLock is the slice of composer.lock this package reads.
type ComposerLock struct {
	Packages    []ComposerPackage `json:"packages"`
	PackagesDev []ComposerPackage `json:"packages-dev"` //nolint:tagliatelle // composer.lock's own key
}

// All returns the runtime and dev packages as one fresh slice. The lock is
// shared through the file cache, so this never appends into its slices.
func (lock *ComposerLock) All() []ComposerPackage {
	return slices.Concat(lock.Packages, lock.PackagesDev)
}

// ComposerLock returns the parsed composer.lock (cached, read-only).
func (p *Project) ComposerLock() (*ComposerLock, error) {
	return loadCached(p.cache, p.Path(ComposerLockFile), func(raw []byte) (*ComposerLock, error) {
		var lock ComposerLock

		err := json.Unmarshal(raw, &lock)
		if err != nil {
			return nil, fmt.Errorf("parse composer.lock: %w", err)
		}

		return &lock, nil
	})
}

// Composer packages whose installed files laraveld reads.
const (
	FrameworkPackage = "laravel/framework"
	HorizonPackage   = "laravel/horizon"
	OctanePackage    = "laravel/octane"
	ReverbPackage    = "laravel/reverb"
	TelescopePackage = "laravel/telescope"
)

// HasPackage reports whether the named composer package is installed.
func (p *Project) HasPackage(name string) bool {
	lock, err := p.ComposerLock()
	if err != nil {
		return false
	}

	return slices.ContainsFunc(lock.All(), func(pkg ComposerPackage) bool { return pkg.Name == name })
}

// errArtisanFailed reads as "php artisan <args> failed: <stderr>".
var errArtisanFailed = errors.New("failed")

// Artisan runs `php artisan <args...>` in the project root and returns trimmed
// stdout. On failure the error includes stderr.
func (p *Project) Artisan(ctx context.Context, args ...string) (string, error) {
	cmd := p.command(ctx, ArtisanCommand(p.php, args...))

	var out, errb strings.Builder

	cmd.Stdout = &out
	cmd.Stderr = &errb

	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}

		return "", fmt.Errorf("php artisan %s %w: %s", strings.Join(args, " "), errArtisanFailed, msg)
	}

	return strings.TrimSpace(out.String()), nil
}

// PHPVersion returns the runtime PHP version (e.g. "8.3.10"), or "" when php
// is unavailable.
func (p *Project) PHPVersion(ctx context.Context) string {
	out, err := p.command(ctx, slices.Concat(p.php, []string{"-r", "echo PHP_VERSION;"})).Output()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

// envFiles are the variables the project's own files set for the
// environment envName: the env file Laravel loads and, for "testing",
// phpunit.xml's <env> entries over it, mirroring how Laravel resolves config
// under tests.
func (p *Project) envFiles(envName string) (map[string]string, error) {
	files, err := p.EnvFile(p.envFile)
	if err != nil {
		return nil, err
	}

	if envName != testingEnv {
		return files, nil
	}

	phpunit, err := p.phpunitEnv()
	if err != nil {
		return nil, err
	}

	maps.Copy(files, phpunit)

	return files, nil
}

// SelectEnvFile is the env file, relative to root, that Laravel's
// LoadEnvironmentVariables loads for the app at root under envName:
// SpecificEnvFile(envName) when it exists, else SpecificEnvFile of the
// APP_ENV processEnv sets when that is truthy and its file exists, else
// DotEnv. processEnv reads the process environment, with the shape of
// os.LookupEnv.
func SelectEnvFile(root, envName string, processEnv func(string) (string, bool)) string {
	if envName != "" && isFile(filepath.Join(root, SpecificEnvFile(envName))) {
		return SpecificEnvFile(envName)
	}

	appEnv, _ := lookupEnv(environment{process: processEnv, files: nil}, appEnvKey)
	if PHPTruthy(appEnv) && isFile(filepath.Join(root, SpecificEnvFile(PHPString(appEnv)))) {
		return SpecificEnvFile(PHPString(appEnv))
	}

	return DotEnv
}

// environment is the variables Laravel's env() sees: a variable the process
// sets wins over the dotenv files, even when empty.
type environment struct {
	process func(string) (string, bool)
	files   map[string]string
}

// lookup is the variable key's raw value and whether it is set.
func (env environment) lookup(key string) (string, bool) {
	if value, set := env.process(key); set {
		return value, true
	}

	value, set := env.files[key]

	return value, set
}

// phpunitEnv reads the <php><env name=… value=…> overrides from phpunit.xml,
// else phpunit.xml.dist, as PHPUnit picks its config: the values Laravel
// applies when running the test suite. A file that cannot be parsed is an
// error wrapping ErrInvalidEnvFile that names it.
func (p *Project) phpunitEnv() (map[string]string, error) {
	for _, name := range []string{"phpunit.xml", "phpunit.xml.dist"} {
		env, err := loadCached(p.cache, p.Path(name), parsePhpunitEnv)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case errors.Is(err, ErrInvalidEnvFile):
			return nil, fmt.Errorf("%s: %w", p.Path(name), err)
		case err != nil:
			return nil, err
		default:
			return env, nil
		}
	}

	return map[string]string{}, nil
}

func (p *Project) command(ctx context.Context, argv []string) *exec.Cmd {
	//nolint:gosec // G204: running the user's configured php in their own app is the point
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = p.root

	return cmd
}

// ScalarString renders a config or JSON scalar as a string: strings as they
// are, numbers and booleans formatted, nil as "".
func ScalarString(value any) string {
	if value == nil {
		return ""
	}

	if s, ok := value.(string); ok {
		return s
	}

	return fmt.Sprint(value)
}
