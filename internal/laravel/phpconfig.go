package laravel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/VKCOM/php-parser/pkg/ast"
	"github.com/VKCOM/php-parser/pkg/conf"
	phperrors "github.com/VKCOM/php-parser/pkg/errors"
	"github.com/VKCOM/php-parser/pkg/parser"
	phpver "github.com/VKCOM/php-parser/pkg/version"
	"github.com/VKCOM/php-parser/pkg/visitor"
	"github.com/VKCOM/php-parser/pkg/visitor/traverser"

	"github.com/stubbedev/laraveld/internal/truncate"
)

// configKeyRe restricts config keys to safe characters before embedding them in
// a php expression for the fallback resolver.
var configKeyRe = regexp.MustCompile(`^[A-Za-z0-9_.*-]+$`)

// phpParserVersion is the newest grammar php-parser implements. Syntax added
// after it (DNF types, typed class constants, property hooks, asymmetric
// visibility, the 8.5 pipe operator, …) is recovered from as a syntax error,
// which parsedFile.partial records so callers never present that AST as
// complete.
func phpParserVersion() *phpver.Version {
	return &phpver.Version{Major: phpParserMajor, Minor: phpParserMinor}
}

const (
	phpParserMajor = 8
	phpParserMinor = 1
)

// PHP literal spellings shared by constant fetches, env() casts and the
// artisan fallback's JSON output.
const (
	phpLitTrue  = "true"
	phpLitFalse = "false"
	phpLitNull  = "null"
)

// PHPExt is the extension of PHP source files.
const PHPExt = ".php"

// Laravel app directories the path helpers resolve to.
const (
	laravelAppDir     = "app"
	laravelConfigDir  = "config"
	laravelStorageDir = "storage"
	laravelDBDir      = "database"
	laravelVendorDir  = "vendor"
)

// vendorConfigDir is where the installed composer package pkg ships its config
// files, relative to the app root.
func vendorConfigDir(pkg string) string {
	return filepath.Join(laravelVendorDir, pkg, laravelConfigDir)
}

// VendorConfigFile is the config file name that the installed composer
// package pkg ships, relative to the app root.
func VendorConfigFile(pkg, name string) string {
	return filepath.Join(vendorConfigDir(pkg), name+PHPExt)
}

// packageConfigs are the config names whose file a package's service provider
// merges under the app's with mergeConfigFrom, by the composer package that
// ships it as config/<name>.php.
func packageConfigs() map[string]string {
	return map[string]string{
		"horizon":   HorizonPackage,
		"octane":    OctanePackage,
		"reverb":    ReverbPackage,
		"telescope": TelescopePackage,
	}
}

// frameworkMergedOptions are the options of each config file whose entries
// LoadConfiguration::mergeableOptions merges a second time, one level down, so
// an app that defines one connection keeps the framework's others.
func frameworkMergedOptions(name string) []string {
	switch name {
	case "auth":
		return []string{"guards", "providers", "passwords"}
	case "broadcasting", "database", "queue":
		return []string{"connections"}
	case "cache":
		return []string{"stores"}
	case "filesystems":
		return []string{"disks"}
	case "logging":
		return []string{"channels"}
	case "mail":
		return []string{"mailers"}
	default:
		return nil
	}
}

// Config read failures. Each reads naturally once wrapped with its context.
var (
	errConfigUnexpectedRoot = errors.New("unexpected AST root")
	errConfigNoReturn       = errors.New("has no return statement")
	errConfigInvalidKey     = errors.New("invalid config key")
	errConfigNonJSON        = errors.New("returned non-JSON")
)

// configPreviewLen bounds how much of a bad artisan reply an error quotes.
const configPreviewLen = 200

// ConfigValue is a resolved config key.
type ConfigValue struct {
	// Value is the key's value; nil when not Found (or set to null).
	Value any
	// Found reports whether the key is set.
	Found bool
	// Lossy reports that static evaluation skipped dynamic constructs or
	// syntax newer than the parser, so Value may be incomplete and only
	// ConfigViaPHP gives the faithful answer.
	Lossy bool
}

// parsedFile is a PHP file's AST. partial reports that the parser hit syntax it
// does not understand and recovered by dropping the surrounding statement, so
// the tree may be missing parts of the file.
type parsedFile struct {
	root    *ast.Root
	partial bool
}

// evaluator evaluates config AST nodes against one project's root and
// environment. lossy records that a dynamic construct (array spread,
// unresolved call) was skipped, so the result is incomplete.
type evaluator struct {
	root  string
	env   environment
	lossy bool
}

// newEvaluator returns an evaluator over the project's current environment:
// its process environment, then its own env files, never another root's.
func (p *Project) newEvaluator() *evaluator {
	return &evaluator{root: p.root, env: p.env, lossy: false}
}

// parseFileAST parses any PHP file to its AST, cached by mtime/size (the lexing
// is the expensive part).
func (p *Project) parseFileAST(path string) (parsedFile, error) {
	return loadCached(p.cache, path, func(src []byte) (parsedFile, error) {
		var syntaxErrs int

		root, perr := parser.Parse(src, conf.Config{
			Version:          phpParserVersion(),
			ErrorHandlerFunc: func(*phperrors.Error) { syntaxErrs++ },
		})
		if perr != nil {
			return parsedFile{}, fmt.Errorf("parse %s: %w", filepath.Base(path), perr)
		}

		fileRoot, isRoot := root.(*ast.Root)
		if !isRoot {
			return parsedFile{}, fmt.Errorf("%w for %s", errConfigUnexpectedRoot, filepath.Base(path))
		}

		return parsedFile{root: fileRoot, partial: syntaxErrs > 0}, nil
	})
}

// ConfigPaths are where one config file name lives, relative to the app root.
type ConfigPaths struct {
	// App is the app's config/<name>.php.
	App string
	// Framework is laravel/framework's config/<name>.php below vendor, empty
	// when the app turns off the framework merge.
	Framework string
	// Package is the config/<name>.php below vendor of the package whose
	// service provider merges it under the app's with mergeConfigFrom, empty
	// when no package does.
	Package string
}

// Files are the paths that are set: the app's, then those Config merges
// under it.
func (paths ConfigPaths) Files() []string {
	return slices.DeleteFunc([]string{paths.App, paths.Framework, paths.Package}, func(file string) bool {
		return file == ""
	})
}

// ConfigFilePaths are the app's, laravel/framework's and a package's files
// for the config file name, whether or not the app merges the framework's.
func ConfigFilePaths(name string) ConfigPaths {
	paths := ConfigPaths{
		App:       filepath.Join(laravelConfigDir, name+PHPExt),
		Framework: VendorConfigFile(FrameworkPackage, name),
		Package:   "",
	}

	if pkg, merged := packageConfigs()[name]; merged {
		paths.Package = VendorConfigFile(pkg, name)
	}

	return paths
}

// readConfigFile resolves the top-level config name the way a booted Laravel
// app holds it: loaded by LoadConfiguration, then merged over the package's
// file of ConfigFilePaths(name).Package as the package's service provider's
// mergeConfigFrom does, array_merge(package, app) at the top level only. An
// error wrapping fs.ErrNotExist means none of these files exists.
func (p *Project) readConfigFile(name string) (ConfigValue, error) {
	pkg, hasPkg, err := p.evalVendorConfigFile(ConfigFilePaths(name).Package)
	if err != nil {
		return notFoundConfig(false), err
	}

	loaded, err := p.loadConfiguration(name)
	if !hasPkg {
		return loaded, err
	}

	appMissing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !appMissing {
		return notFoundConfig(false), err
	}

	if appMissing {
		return pkg, nil
	}

	merged, _ := mergeConfigArrays(pkg, loaded)

	return merged, nil
}

// loadConfiguration resolves the top-level config name the way Laravel's
// LoadConfiguration does: config/<name>.php merged over the framework's
// vendor/laravel/framework/config/<name>.php (unless bootstrap/app.php turns
// that merge off), either one alone when the other is absent, then each
// config/<name>.<key>.php and config/<name>/<key>.php set at its dotted key.
// Without config/<name>.php the framework's file is set last, so it replaces
// what the nested files set. An error wrapping fs.ErrNotExist means none of
// these files exists.
func (p *Project) loadConfiguration(name string) (ConfigValue, error) {
	base, hasBase, err := p.frameworkConfig(name)
	if err != nil {
		return notFoundConfig(false), err
	}

	files, err := p.appConfigFilesOf(name)
	if err != nil {
		return notFoundConfig(false), err
	}

	if len(files) == 0 || files[0].key != name {
		if hasBase {
			return base, nil
		}

		if len(files) == 0 {
			return notFoundConfig(false), fmt.Errorf("read config %q: %w", name, fs.ErrNotExist)
		}

		return p.setNestedConfig(name, notFoundConfig(false), files)
	}

	app, err := p.evalConfigFile(files[0].path)
	if err != nil {
		return notFoundConfig(false), err
	}

	if hasBase {
		app = mergeFrameworkConfig(name, base, app)
	}

	return p.setNestedConfig(name, app, files[1:])
}

// setNestedConfig is Repository::set of each nested file's value at its key
// below name, in key order, over the value config name already has.
func (p *Project) setNestedConfig(name string, value ConfigValue, files []configFile) (ConfigValue, error) {
	for _, file := range files {
		nested, err := p.evalConfigFile(file.path)
		if err != nil {
			return notFoundConfig(false), err
		}

		value.Lossy = value.Lossy || nested.Lossy
		if !nested.Found {
			continue
		}

		path := strings.Split(strings.TrimPrefix(file.key, name+configKeySep), configKeySep)
		value.Value = phpArraySet(value.Value, path, nested.Value)
		value.Found = true
	}

	return value, nil
}

// phpArraySet is Laravel's Arr::set(target, path, val) on a copy of target:
// every container on the way that is not an array becomes an empty one.
func phpArraySet(target any, path []string, val any) any {
	if len(path) == 0 {
		return val
	}

	var arr map[string]any

	switch typed := target.(type) {
	case map[string]any:
		arr = maps.Clone(typed)
	case []any:
		arr = make(map[string]any, len(typed)+1)
		for i, elem := range typed {
			arr[strconv.Itoa(i)] = elem
		}
	default:
		arr = map[string]any{}
	}

	arr[path[0]] = phpArraySet(arr[path[0]], path[1:], val)

	return arr
}

// configKeySep separates the segments of a dotted config key.
const configKeySep = "."

// Settings of the entries of a config array (a database or queue connection,
// a cache store, a log channel, the failed-job store, a Horizon supervisor).
const (
	// PrefixKey is the setting of a cache store or a database connection that
	// sets the prefix of its keys or of its tables.
	PrefixKey = "prefix"
	// DriverKey is the setting that names the driver an entry uses.
	DriverKey = "driver"
	// ConnectionKey is the setting that names the database, Redis or queue
	// connection an entry uses.
	ConnectionKey = "connection"
	// TableKey is the setting that names the database table an entry stores
	// its rows in.
	TableKey = "table"
	// QueueKey is the setting that names the queue a queue connection pushes
	// to by default, or the queues a Horizon supervisor works.
	QueueKey = "queue"
	// HostKey and PortKey are the settings of a database, Redis or queue
	// connection that name the host and port of its server.
	HostKey = "host"
	PortKey = "port"
)

// configFile is one file LoadConfiguration::getConfigurationFiles loads: its
// key, the directory path below config/ and the base name joined by dots, and
// its path relative to the app root.
type configFile struct {
	key  string
	path string
}

// appConfigFiles lists the app's config/**/*.php the way
// LoadConfiguration::getConfigurationFiles does, skipping dot files and
// directories as its Finder does, sorted by key so that each file comes
// before those nested below its key. An error wrapping fs.ErrNotExist means
// the app has no config directory.
func (p *Project) appConfigFiles() ([]configFile, error) {
	dir := p.Path(laravelConfigDir)

	var files []configFile

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if path != dir && hiddenConfigEntry(entry) {
			if entry.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if entry.IsDir() || !strings.HasSuffix(entry.Name(), PHPExt) {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return fmt.Errorf("config file %s: %w", path, err)
		}

		key := strings.ReplaceAll(filepath.ToSlash(strings.TrimSuffix(rel, PHPExt)), "/", configKeySep)
		files = append(files, configFile{key: key, path: filepath.Join(laravelConfigDir, rel)})

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list config files: %w", err)
	}

	slices.SortStableFunc(files, func(a, b configFile) int { return cmp.Compare(a.key, b.key) })

	return files, nil
}

// appConfigFilesOf is appConfigFiles under the top-level config name: none
// when the app has no config directory.
func (p *Project) appConfigFilesOf(name string) ([]configFile, error) {
	files, err := p.appConfigFiles()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(files, func(file configFile) bool {
		top, _, _ := strings.Cut(file.key, configKeySep)

		return top != name
	}), nil
}

// frameworkConfig is the framework's config file name as LoadConfiguration
// merges it under the app's; hasBase is false when the app turns the merge
// off or the framework has no such file. It is Lossy when bootstrap/app.php
// was only partly parsed, since the dropped part may turn the merge off.
func (p *Project) frameworkConfig(name string) (ConfigValue, bool, error) {
	merge, err := p.frameworkConfigMerge()
	if err != nil {
		return notFoundConfig(false), false, err
	}

	base, hasBase, err := p.evalVendorConfigFile(merge.paths(name).Framework)
	if err != nil || !hasBase {
		return notFoundConfig(false), false, err
	}

	base.Lossy = base.Lossy || merge.lossy

	return base, true, nil
}

// evalVendorConfigFile is evalConfigFile of a config file a package ships
// below vendor; found is false when rel is empty or the package is not
// installed.
func (p *Project) evalVendorConfigFile(rel string) (ConfigValue, bool, error) {
	if rel == "" {
		return notFoundConfig(false), false, nil
	}

	value, err := p.evalConfigFile(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return notFoundConfig(false), false, nil
	}

	if err != nil {
		return notFoundConfig(false), false, err
	}

	return value, true, nil
}

// BootstrapAppFile is the app's bootstrap script, relative to the app root,
// that builds the Application (Laravel 11+).
const BootstrapAppFile = "bootstrap/app.php"

// dontMergeFrameworkConfigMethod is the Application method that turns off
// LoadConfiguration's merge of the framework's config files.
const dontMergeFrameworkConfigMethod = "dontMergeFrameworkConfiguration"

// frameworkConfigMerge is whether LoadConfiguration merges the framework's
// config files: enabled unless bootstrap/app.php calls
// dontMergeFrameworkConfiguration, lossy when that file was only partly
// parsed and the call may be in the dropped part.
type frameworkConfigMerge struct {
	enabled bool
	lossy   bool
}

// paths are the files LoadConfiguration consults for the config file name
// under this merge setting.
func (m frameworkConfigMerge) paths(name string) ConfigPaths {
	paths := ConfigFilePaths(name)
	if !m.enabled {
		paths.Framework = ""
	}

	return paths
}

// ConfigLookupPaths are the top-level files Config consults for the config
// file name: the app's, the framework's unless bootstrap/app.php turns that
// merge off, and the package's that a service provider merges with
// mergeConfigFrom, which that setting does not affect.
func (p *Project) ConfigLookupPaths(name string) (ConfigPaths, error) {
	merge, err := p.frameworkConfigMerge()
	if err != nil {
		return ConfigPaths{}, err
	}

	return merge.paths(name), nil
}

// ConfigSources are the files of ConfigLookupPaths(name) that exist, in
// lookup order, relative to the app root: the top-level files that supply
// the config file name.
func (p *Project) ConfigSources(name string) ([]string, error) {
	paths, err := p.ConfigLookupPaths(name)
	if err != nil {
		return nil, err
	}

	var sources []string

	for _, rel := range paths.Files() {
		exists, err := p.configFileExists(rel)
		if err != nil {
			return nil, err
		}

		if exists {
			sources = append(sources, rel)
		}
	}

	return sources, nil
}

// configFileExists reports whether the config file at rel (relative to the
// app root) exists, through the same cached parse Config reads it with.
func (p *Project) configFileExists(rel string) (bool, error) {
	_, err := p.parseFileAST(p.Path(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("config file %s: %w", rel, err)
	}

	return true, nil
}

// frameworkConfigMerge reads bootstrap/app.php for a
// dontMergeFrameworkConfiguration call; an app without that file (Laravel 10
// and older) keeps the merge on, as Application does by default.
func (p *Project) frameworkConfigMerge() (frameworkConfigMerge, error) {
	file, err := p.parseFileAST(p.Path(BootstrapAppFile))
	if errors.Is(err, fs.ErrNotExist) {
		return frameworkConfigMerge{enabled: true, lossy: false}, nil
	}

	if err != nil {
		return frameworkConfigMerge{enabled: true, lossy: false}, err
	}

	finder := &methodCallFinder{Null: visitor.Null{}, method: dontMergeFrameworkConfigMethod, found: false}
	traverser.NewTraverser(finder).Traverse(file.root)

	if finder.found {
		return frameworkConfigMerge{enabled: false, lossy: false}, nil
	}

	return frameworkConfigMerge{enabled: true, lossy: file.partial}, nil
}

// methodCallFinder records whether an AST calls method (case-insensitive, as
// PHP method names are) on any object.
type methodCallFinder struct {
	visitor.Null

	method string
	found  bool
}

// ExprMethodCall matches $obj->method(...).
func (f *methodCallFinder) ExprMethodCall(call *ast.ExprMethodCall) {
	f.match(call.Method)
}

// ExprNullsafeMethodCall matches $obj?->method(...).
func (f *methodCallFinder) ExprNullsafeMethodCall(call *ast.ExprNullsafeMethodCall) {
	f.match(call.Method)
}

func (f *methodCallFinder) match(method ast.Vertex) {
	f.found = f.found || strings.EqualFold(identString(method), f.method)
}

// evalConfigFile evaluates the value the config file at rel (relative to the
// app root) returns against the current env. Its Lossy reports that a dynamic
// construct or unparseable syntax was skipped; it is not Found when the
// return statement itself was unparseable.
func (p *Project) evalConfigFile(rel string) (ConfigValue, error) {
	file, err := p.parseFileAST(p.Path(rel))
	if err != nil {
		return notFoundConfig(false), err
	}

	eval := p.newEvaluator()
	eval.lossy = file.partial

	for _, stmt := range file.root.Stmts {
		if ret, isReturn := stmt.(*ast.StmtReturn); isReturn {
			val := eval.evalPHP(ret.Expr)

			return ConfigValue{Value: val, Found: true, Lossy: eval.lossy}, nil
		}
	}

	if file.partial {
		return notFoundConfig(true), nil
	}

	return notFoundConfig(false), fmt.Errorf("%s %w", rel, errConfigNoReturn)
}

// notFoundConfig is an unset ConfigValue, lossy when a skipped construct may
// have set it.
func notFoundConfig(lossy bool) ConfigValue {
	return ConfigValue{Value: nil, Found: false, Lossy: lossy}
}

// mergeConfigArrays is array_merge(base, app) of two config file values,
// and whether both were merged. An unreadable app value leaves base's, and
// shapes array_merge rejects leave app's; both are Lossy, since only PHP
// knows the booted value.
func mergeConfigArrays(base, app ConfigValue) (ConfigValue, bool) {
	if !app.Found {
		return ConfigValue{Value: base.Value, Found: base.Found, Lossy: true}, false
	}

	if !base.Found {
		return ConfigValue{Value: app.Value, Found: true, Lossy: true}, false
	}

	merged := phpArrayMerge(base.Value, app.Value)
	if merged == nil {
		return ConfigValue{Value: app.Value, Found: true, Lossy: true}, false
	}

	return ConfigValue{Value: merged, Found: true, Lossy: base.Lossy || app.Lossy}, true
}

// mergeFrameworkConfig is LoadConfiguration::loadConfigurationFile's merge:
// mergeConfigArrays(base, app), then array_merge again one level down for
// each of frameworkMergedOptions(name) the merged file sets.
func mergeFrameworkConfig(name string, base, app ConfigValue) ConfigValue {
	top, mergedBoth := mergeConfigArrays(base, app)
	baseMap, baseIsMap := base.Value.(map[string]any)

	merged, isMap := top.Value.(map[string]any)
	if !mergedBoth || !baseIsMap || !isMap {
		return top
	}

	for _, option := range frameworkMergedOptions(name) {
		if merged[option] == nil {
			continue
		}

		sub := phpArrayMerge(baseMap[option], merged[option])
		if sub == nil {
			top.Lossy = true

			continue
		}

		merged[option] = sub
	}

	return top
}

// phpArrayMerge is PHP's array_merge(base, over) for evaluated arrays: keyed
// entries of over replace base's, list entries append. It is nil for the
// argument shapes array_merge rejects or that the evaluator cannot combine,
// which includes keyed arrays with integer keys: array_merge renumbers those
// in insertion order, which an evaluated map does not keep.
func phpArrayMerge(base, over any) any {
	switch baseArr := base.(type) {
	case map[string]any:
		overArr, isMap := over.(map[string]any)
		if !isMap || hasPHPIntKey(baseArr) || hasPHPIntKey(overArr) {
			return nil
		}

		merged := maps.Clone(baseArr)
		maps.Copy(merged, overArr)

		return merged
	case []any:
		overArr, isList := over.([]any)
		if !isList {
			return nil
		}

		return slices.Concat(baseArr, overArr)
	default:
		return nil
	}
}

// hasPHPIntKey reports whether arr has a key PHP stores as an integer: a
// decimal integer string without leading zeros or a plus sign.
func hasPHPIntKey(arr map[string]any) bool {
	for key := range arr {
		num, err := strconv.ParseInt(key, 10, 64)
		if err == nil && strconv.FormatInt(num, 10) == key {
			return true
		}
	}

	return false
}

// ConfigViaPHP resolves a config key by booting the app via artisan and
// returning the merged value as JSON, Found when config()->has it, so a key
// set to null is Found. It is the slow path for keys whose static read is
// Lossy.
func (p *Project) ConfigViaPHP(ctx context.Context, key string) (ConfigValue, error) {
	notFound := ConfigValue{Value: nil, Found: false, Lossy: false}

	if key == "" || !configKeyRe.MatchString(key) {
		return notFound, fmt.Errorf("%w %q", errConfigInvalidKey, key)
	}

	out, err := p.Artisan(ctx, "tinker",
		"--execute=echo json_encode(['found' => config()->has('"+key+"'), 'value' => config('"+key+"')]);")
	if err != nil {
		return notFound, err
	}

	var reply phpConfigReply

	err = json.Unmarshal([]byte(out), &reply)
	if err != nil {
		return notFound, fmt.Errorf("php config(%q) %w: %s", key, errConfigNonJSON, preview(out))
	}

	return ConfigValue{Value: reply.Value, Found: reply.Found, Lossy: false}, nil
}

// phpConfigReply is what ConfigViaPHP's tinker call prints.
type phpConfigReply struct {
	Found bool `json:"found"`
	Value any  `json:"value"`
}

// preview cuts s to configPreviewLen bytes without leaving a split UTF-8
// sequence, marking the cut.
func preview(s string) string {
	if len(s) <= configPreviewLen {
		return s
	}

	return truncate.UTF8(s, configPreviewLen) + "…"
}

// Config statically resolves a dotted config key (name.path.into.array): the
// first segment is the top-level config name, the rest navigate its value.
func (p *Project) Config(key string) (ConfigValue, error) {
	segs := strings.Split(key, configKeySep)

	file, err := p.readConfigFile(segs[0])
	if err != nil || !file.Found {
		return file, err
	}

	val := file.Value

	for _, seg := range segs[1:] {
		obj, isMap := val.(map[string]any)
		if !isMap {
			return notFoundConfig(file.Lossy), nil
		}

		var present bool

		val, present = obj[seg]
		if !present {
			return notFoundConfig(file.Lossy), nil
		}
	}

	return ConfigValue{Value: val, Found: true, Lossy: file.Lossy}, nil
}

// LookupConfigString returns a scalar config value cast to a string as PHP
// casts it (PHPString), and whether it is set: false when the key is
// missing, an array or unreadable. An empty string is set, and so are null
// and false, which cast empty, since config($key, $default) returns them
// rather than its default.
func (p *Project) LookupConfigString(key string) (string, bool) {
	value, err := p.Config(key)
	if err != nil || !value.Found {
		return "", false
	}

	switch value.Value.(type) {
	case map[string]any, []any:
		return "", false
	default:
		return PHPString(value.Value), true
	}
}

// ConfigStringOr is LookupConfigString's value, or def when it is not set, as
// config($key, $default) resolves it: an empty string and null are kept.
func (p *Project) ConfigStringOr(key, def string) string {
	if value, found := p.LookupConfigString(key); found {
		return value
	}

	return def
}

// ConfigMap returns a config value that is an array with string keys, or nil.
func (p *Project) ConfigMap(key string) map[string]any {
	value, err := p.Config(key)
	if err != nil || !value.Found {
		return nil
	}

	obj, isMap := value.Value.(map[string]any)
	if !isMap {
		return nil
	}

	return obj
}

// ConfigFiles lists the config names Config resolves, sorted: the app's
// config/**/*.php keyed as LoadConfiguration keys them (config/services/foo.php
// is services.foo), the framework's merged under them unless
// bootstrap/app.php turns that merge off, and those installed packages merge
// with mergeConfigFrom. An error wrapping fs.ErrNotExist means the app has no
// config directory and nothing to merge under one.
func (p *Project) ConfigFiles() ([]string, error) {
	pkgNames, err := p.packageConfigNames()
	if err != nil {
		return nil, err
	}

	names, err := p.loadConfigurationNames()
	if errors.Is(err, fs.ErrNotExist) && len(pkgNames) > 0 {
		return pkgNames, nil
	}

	if err != nil {
		return nil, err
	}

	names = append(names, pkgNames...)
	slices.Sort(names)

	return slices.Compact(names), nil
}

// packageConfigNames are the sorted names of the config files installed
// packages merge with mergeConfigFrom.
func (p *Project) packageConfigNames() ([]string, error) {
	var names []string

	for _, name := range slices.Sorted(maps.Keys(packageConfigs())) {
		exists, err := p.configFileExists(ConfigFilePaths(name).Package)
		if err != nil {
			return nil, err
		}

		if exists {
			names = append(names, name)
		}
	}

	return names, nil
}

// loadConfigurationNames are the config names LoadConfiguration loads,
// unsorted. An error wrapping fs.ErrNotExist means the app has no config
// directory and no framework one to merge.
func (p *Project) loadConfigurationNames() ([]string, error) {
	merge, err := p.frameworkConfigMerge()
	if err != nil {
		return nil, err
	}

	files, appErr := p.appConfigFiles()
	if appErr != nil && !errors.Is(appErr, fs.ErrNotExist) {
		return nil, appErr
	}

	out := make([]string, 0, len(files))
	for _, file := range files {
		out = append(out, file.key)
	}

	if !merge.enabled {
		return out, appErr
	}

	names, baseErr := p.frameworkConfigNames()
	if baseErr != nil && !errors.Is(baseErr, fs.ErrNotExist) {
		return nil, baseErr
	}

	if appErr != nil && baseErr != nil {
		return nil, errors.Join(appErr, baseErr)
	}

	return append(out, names...), nil
}

// frameworkConfigNames are the names of the framework's config files. An
// error wrapping fs.ErrNotExist means it ships none (Laravel 10 and older).
func (p *Project) frameworkConfigNames() ([]string, error) {
	entries, err := os.ReadDir(p.Path(vendorConfigDir(FrameworkPackage)))
	if err != nil {
		return nil, fmt.Errorf("list framework config files: %w", err)
	}

	names := make([]string, 0, len(entries))

	for _, entry := range entries {
		name, isPHP := strings.CutSuffix(entry.Name(), PHPExt)
		if isPHP && !entry.IsDir() && !hiddenConfigEntry(entry) {
			names = append(names, name)
		}
	}

	return names, nil
}

// hiddenConfigEntry reports a dot file or directory, which the Finder
// LoadConfiguration lists config files with ignores.
func hiddenConfigEntry(entry fs.DirEntry) bool {
	return strings.HasPrefix(entry.Name(), ".")
}

// evalScalar evaluates literal scalar nodes, returning ok=false for non-scalars.
func evalScalar(node ast.Vertex) (any, bool) {
	switch scalar := node.(type) {
	case *ast.ScalarString:
		return unquotePHP(string(scalar.Value)), true
	case *ast.ScalarLnumber:
		num, _ := strconv.ParseInt(string(scalar.Value), 0, 64)

		return num, true
	case *ast.ScalarDnumber:
		num, _ := strconv.ParseFloat(string(scalar.Value), 64)

		return num, true
	case *ast.ScalarEncapsed:
		var buf strings.Builder

		for _, part := range scalar.Parts {
			if strPart, isStr := part.(*ast.ScalarEncapsedStringPart); isStr {
				buf.Write(strPart.Value)
			}
		}

		return buf.String(), true
	default:
		return nil, false
	}
}

// evalPHP evaluates a config AST node to a Go value.
func (e *evaluator) evalPHP(node ast.Vertex) any {
	if val, ok := evalScalar(node); ok {
		return val
	}

	switch expr := node.(type) {
	case *ast.ExprArray:
		return e.evalArray(expr)
	case *ast.ExprFunctionCall:
		return e.evalCall(nameString(expr.Function), expr.Args)
	case *ast.ExprStaticCall:
		return e.evalStaticCall(nameString(expr.Class), identString(expr.Call), expr.Args)
	default:
		return e.evalOperator(node)
	}
}

// evalOperator handles constant/operator/expression nodes. Anything it doesn't
// model marks the eval lossy, so callers ask PHP instead of trusting the nil.
func (e *evaluator) evalOperator(node ast.Vertex) any {
	if val, ok := evalConstant(node); ok {
		return val
	}

	if val, ok := e.evalConversion(node); ok {
		return val
	}

	if val, ok := e.evalControl(node); ok {
		return val
	}

	e.lossy = true

	return nil
}

// evalConstant resolves nil, bare constants and class constants.
func evalConstant(node ast.Vertex) (any, bool) {
	switch expr := node.(type) {
	case nil:
		return nil, true
	case *ast.ExprConstFetch:
		return constFetchValue(nameString(expr.Const)), true
	case *ast.ExprClassConstFetch:
		if identString(expr.Const) == "class" {
			return nameString(expr.Class), true
		}

		return nameString(expr.Class) + "::" + identString(expr.Const), true
	default:
		return nil, false
	}
}

// constFetchValue maps true/false/null (any case) to Go values; other
// constants evaluate to their name.
func constFetchValue(name string) any {
	switch strings.ToLower(name) {
	case phpLitTrue:
		return true
	case phpLitFalse:
		return false
	case phpLitNull:
		return nil
	default:
		return name
	}
}

// evalConversion handles casts, unary minus and string concatenation.
func (e *evaluator) evalConversion(node ast.Vertex) (any, bool) {
	switch expr := node.(type) {
	case *ast.ExprUnaryMinus:
		return phpNegate(e.evalPHP(expr.Expr)), true
	case *ast.ExprBinaryConcat:
		return PHPString(e.evalPHP(expr.Left)) + PHPString(e.evalPHP(expr.Right)), true
	case *ast.ExprCastString:
		return PHPString(e.evalPHP(expr.Expr)), true
	case *ast.ExprCastBool:
		return PHPTruthy(e.evalPHP(expr.Expr)), true
	case *ast.ExprCastInt:
		return int64(phpFloat(e.evalPHP(expr.Expr))), true
	case *ast.ExprCastDouble:
		return phpFloat(e.evalPHP(expr.Expr)), true
	default:
		return nil, false
	}
}

// phpNegate negates a number; anything else evaluates to nil.
func phpNegate(val any) any {
	switch num := val.(type) {
	case int64:
		return -num
	case float64:
		return -num
	default:
		return nil
	}
}

// evalControl handles ??, parentheses, ternaries and boolean not.
func (e *evaluator) evalControl(node ast.Vertex) (any, bool) {
	switch expr := node.(type) {
	case *ast.ExprBinaryCoalesce:
		if left := e.evalPHP(expr.Left); left != nil {
			return left, true
		}

		return e.evalPHP(expr.Right), true
	case *ast.ExprBrackets:
		return e.evalPHP(expr.Expr), true
	case *ast.ExprTernary:
		return e.evalTernary(expr), true
	case *ast.ExprBooleanNot:
		return !PHPTruthy(e.evalPHP(expr.Expr)), true
	default:
		return nil, false
	}
}

// evalTernary evaluates `a ? b : c` and the short `a ?: c` form.
func (e *evaluator) evalTernary(expr *ast.ExprTernary) any {
	cond := e.evalPHP(expr.Cond)
	if !PHPTruthy(cond) {
		return e.evalPHP(expr.IfFalse)
	}

	if expr.IfTrue != nil {
		return e.evalPHP(expr.IfTrue)
	}

	return cond
}

// phpPrecision is PHP's default `precision` ini: the significant digits its
// string conversion gives a float.
const phpPrecision = 14

// PHPString converts a value the way PHP's string conversion does: null and
// false are "", true is "1", floats as phpFloatString renders them, arrays
// are "Array".
func PHPString(val any) string {
	switch typed := val.(type) {
	case nil:
		return ""
	case bool:
		if typed {
			return "1"
		}

		return ""
	case string:
		return typed
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return phpFloatString(typed)
	case []any, map[string]any:
		return "Array"
	default:
		return fmt.Sprint(val)
	}
}

// phpFloatString renders value as PHP's string conversion does: rounded to
// phpPrecision significant digits without trailing zeros, in exponent form
// ("1.0E+20", "1.5E-7") when the exponent is below -4 or at least
// phpPrecision, and INF, -INF and NAN for the values without digits.
func phpFloatString(value float64) string {
	switch {
	case math.IsNaN(value):
		return "NAN"
	case math.IsInf(value, 1):
		return "INF"
	case math.IsInf(value, -1):
		return "-INF"
	}

	formatted := strconv.FormatFloat(value, 'g', phpPrecision, 64)

	mantissa, exponent, scientific := strings.Cut(formatted, "e")
	if !scientific {
		return formatted
	}

	if phpTieRoundsDown(value) {
		mantissa, _, _ = strings.Cut(strconv.FormatFloat(value, 'e', phpPrecision-1, 64), "e")
	}

	if !strings.Contains(mantissa, ".") {
		mantissa += ".0"
	}

	return mantissa + "E" + exponent[:1] + strings.TrimLeft(exponent[1:], "0")
}

// phpTieRoundsDown reports whether value is an integer of phpPrecision+1
// digits that ends in 5 and rounds down to even: PHP then keeps the trailing
// zeros of its phpPrecision digits, as in 1.0000000000000E+14.
func phpTieRoundsDown(value float64) bool {
	abs := math.Abs(value)
	if abs < math.Pow10(phpPrecision) || abs >= math.Pow10(phpPrecision+1) || abs != math.Trunc(abs) {
		return false
	}

	whole := int64(abs)

	return whole%10 == 5 && whole/10%2 == 0
}

// PHPTruthy reports PHP truthiness: null, false, 0, 0.0, "", "0" and empty
// arrays are false; everything else is true.
func PHPTruthy(val any) bool {
	switch typed := val.(type) {
	case nil:
		return false
	case bool:
		return typed
	case int64:
		return typed != 0
	case float64:
		return typed != 0
	case string:
		return typed != "" && typed != "0"
	case []any:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	default:
		return true
	}
}

// phpFloat converts a scalar to a number the way PHP's numeric casts do for the
// values config files hold (leading-numeric strings, bools, null).
func phpFloat(val any) float64 {
	switch typed := val.(type) {
	case bool:
		if typed {
			return 1
		}

		return 0
	case int64:
		return float64(typed)
	case float64:
		return typed
	case string:
		num, _ := strconv.ParseFloat(leadingNumber.FindString(strings.TrimSpace(typed)), 64)

		return num
	default:
		return 0
	}
}

var leadingNumber = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?`)

// evalStaticCall handles the static helpers Laravel's stock config files call,
// such as Str::slug(env('APP_NAME', 'laravel'), '_') for cache and redis key
// prefixes. Any other call marks the eval lossy.
func (e *evaluator) evalStaticCall(class, method string, args []ast.Vertex) any {
	vals := e.evalArgs(args)

	if class == "Str" || class == "Illuminate\\Support\\Str" {
		arg := func(i int, def string) string {
			if i < len(vals) {
				return PHPString(vals[i])
			}

			return def
		}

		switch method {
		case "slug":
			if slug, ok := strSlug(arg(0, ""), arg(1, "-")); ok {
				return slug
			}
		case "lower":
			return strings.ToLower(arg(0, ""))
		case "upper":
			return strings.ToUpper(arg(0, ""))
		default:
		}
	}

	e.lossy = true

	return nil
}

// strSlug mirrors Laravel's Str::slug for ASCII input. It reports false for
// input it can't reproduce faithfully: non-ASCII text, which Laravel first
// transliterates, or an empty separator.
func strSlug(title, sep string) (string, bool) {
	if sep == "" {
		return "", false
	}

	for i := range len(title) {
		if title[i] >= utf8.RuneSelf {
			return "", false
		}
	}

	flip := "-"
	if sep == "-" {
		flip = "_"
	}

	qs := regexp.QuoteMeta(sep)
	title = regexp.MustCompile(`[`+regexp.QuoteMeta(flip)+`]+`).ReplaceAllLiteralString(title, sep)
	title = strings.ReplaceAll(title, "@", sep+"at"+sep)
	title = regexp.MustCompile(`[^`+qs+`\pL\pN\s]+`).ReplaceAllLiteralString(strings.ToLower(title), "")
	title = regexp.MustCompile(`[`+qs+`\s]+`).ReplaceAllLiteralString(title, sep)

	return strings.Trim(title, sep), true
}

// evalArray evaluates an array literal: a map when any item is keyed, else a
// list.
func (e *evaluator) evalArray(arr *ast.ExprArray) any {
	if arrayHasKey(arr) {
		return e.evalKeyedArray(arr)
	}

	out := []any{}

	for _, item := range arr.Items {
		if elem, isItem := item.(*ast.ExprArrayItem); isItem && elem.Val != nil && elem.EllipsisTkn == nil {
			out = append(out, e.evalPHP(elem.Val))
		}
	}

	return out
}

// arrayHasKey reports whether any non-spread item carries an explicit key.
func arrayHasKey(arr *ast.ExprArray) bool {
	for _, item := range arr.Items {
		if elem, isItem := item.(*ast.ExprArrayItem); isItem && elem.Key != nil && elem.EllipsisTkn == nil {
			return true
		}
	}

	return false
}

func (e *evaluator) evalKeyedArray(arr *ast.ExprArray) map[string]any {
	out := map[string]any{}
	idx := 0

	for _, item := range arr.Items {
		elem, isItem := item.(*ast.ExprArrayItem)
		if isItem && elem.EllipsisTkn != nil {
			e.lossy = true

			continue
		}

		if !isItem || elem.Val == nil {
			continue
		}

		var key string
		if elem.Key != nil {
			key = PHPString(e.evalPHP(elem.Key))
		} else {
			key = strconv.Itoa(idx)
			idx++
		}

		out[key] = e.evalPHP(elem.Val)
	}

	return out
}

// evalArgs evaluates a call's positional arguments.
func (e *evaluator) evalArgs(args []ast.Vertex) []any {
	vals := make([]any, 0, len(args))
	for _, node := range args {
		if arg, isArg := node.(*ast.Argument); isArg {
			vals = append(vals, e.evalPHP(arg.Expr))
		}
	}

	return vals
}

// evalCall handles the functions Laravel config files use.
func (e *evaluator) evalCall(name string, args []ast.Vertex) any {
	vals := e.evalArgs(args)

	if val, ok := e.evalBuiltin(name, vals); ok {
		return val
	}

	return e.unresolvedCall(name)
}

// evalBuiltin dispatches the modeled functions. ok=false means the function,
// or the form it was called in, isn't modeled.
func (e *evaluator) evalBuiltin(name string, vals []any) (any, bool) {
	if dir, isPathHelper := pathHelperDir(name); isPathHelper {
		return e.evalPathHelper(dir, vals), true
	}

	switch name {
	case "env":
		return e.evalEnvCall(vals), true
	case "explode":
		return evalExplode(vals)
	case "trim", "rtrim", "ltrim":
		return evalTrimCall(name, vals)
	case "array_filter":
		return evalArrayFilter(vals)
	case "parse_url":
		return evalParseURL(vals)
	default:
		return nil, false
	}
}

// evalTrimCall is trim/rtrim/ltrim($str[, $chars]).
func evalTrimCall(trimFn string, vals []any) (any, bool) {
	if len(vals) != 1 && len(vals) != phpArgPair {
		return nil, false
	}

	return phpTrim(trimFn, PHPString(vals[0]), vals[1:]), true
}

// evalArrayFilter models only the callback-less form, which drops falsy
// values.
func evalArrayFilter(vals []any) (any, bool) {
	if len(vals) != 1 {
		return nil, false
	}

	return filterTruthy(vals[0]), true
}

// evalParseURL is parse_url($url, PHP_URL_*); the one-argument form returns
// an array we don't model.
func evalParseURL(vals []any) (any, bool) {
	if len(vals) != phpArgPair {
		return nil, false
	}

	return parseURLComponent(PHPString(vals[0]), PHPString(vals[1]))
}

// phpArgPair is the argument count of the two-argument call forms modeled.
const phpArgPair = 2

// evalEnvCall is env($key, $default): the .env value cast like Laravel does,
// else the default (or null).
func (e *evaluator) evalEnvCall(vals []any) any {
	if len(vals) == 0 {
		return nil
	}

	if value, found := lookupEnv(e.env, PHPString(vals[0])); found {
		return value
	}

	if len(vals) > 1 {
		return vals[1]
	}

	return nil
}

// pathHelperDir maps a Laravel path helper to its directory under the app
// root ("" for base_path).
func pathHelperDir(name string) (string, bool) {
	switch name {
	case "storage_path":
		return laravelStorageDir, true
	case "base_path":
		return "", true
	case "app_path":
		return laravelAppDir, true
	case "public_path":
		return "public", true
	case "resource_path":
		return "resources", true
	case "database_path":
		return laravelDBDir, true
	case "config_path":
		return laravelConfigDir, true
	default:
		return "", false
	}
}

// evalPathHelper is storage_path($sub) and friends: root/dir/sub.
func (e *evaluator) evalPathHelper(dir string, vals []any) string {
	parts := []string{e.root}
	if dir != "" {
		parts = append(parts, dir)
	}

	if len(vals) > 0 {
		parts = append(parts, PHPString(vals[0]))
	}

	return filepath.Join(parts...)
}

// evalExplode is explode($sep, $str) with a non-empty separator.
func evalExplode(vals []any) (any, bool) {
	if len(vals) != phpArgPair || PHPString(vals[0]) == "" {
		return nil, false
	}

	parts := strings.Split(PHPString(vals[1]), PHPString(vals[0]))

	out := make([]any, len(parts))
	for i, part := range parts {
		out[i] = part
	}

	return out, true
}

// unresolvedCall marks the eval lossy and returns a placeholder for a call we
// can't evaluate statically.
func (e *evaluator) unresolvedCall(name string) any {
	e.lossy = true

	return fmt.Sprintf("<%s(...)>", name)
}

// phpTrimChars are the characters trim strips by default.
const phpTrimChars = " \t\n\r\x00\x0B"

// phpTrim implements trim/rtrim/ltrim with PHP's default character set or an
// explicit one (ranges like "a..z" aren't supported and are taken literally).
func phpTrim(trimFn, str string, chars []any) string {
	cut := phpTrimChars
	if len(chars) == 1 {
		cut = PHPString(chars[0])
	}

	switch trimFn {
	case "rtrim":
		return strings.TrimRight(str, cut)
	case "ltrim":
		return strings.TrimLeft(str, cut)
	default:
		return strings.Trim(str, cut)
	}
}

// filterTruthy is array_filter without a callback: falsy values are dropped.
// Lists stay lists (PHP would keep the original integer keys).
func filterTruthy(val any) any {
	switch typed := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, elem := range typed {
			if PHPTruthy(elem) {
				out[k] = elem
			}
		}

		return out
	case []any:
		out := make([]any, 0, len(typed))
		for _, val := range typed {
			if PHPTruthy(val) {
				out = append(out, val)
			}
		}

		return out
	default:
		return nil
	}
}

// parseURLComponent is parse_url($url, PHP_URL_*) for the components config
// files ask for. A missing component is null, as in PHP.
func parseURLComponent(raw, component string) (any, bool) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, true
	}

	if component == "PHP_URL_PORT" {
		port, perr := strconv.ParseInt(parsed.Port(), 10, 64)
		if perr != nil {
			return nil, true
		}

		return port, true
	}

	val, known := urlStringComponent(parsed, component)
	if !known {
		return nil, false
	}

	if val == "" {
		return nil, true
	}

	return val, true
}

// urlStringComponent returns the string-valued PHP_URL_* components.
func urlStringComponent(parsed *url.URL, component string) (string, bool) {
	switch component {
	case "PHP_URL_SCHEME":
		return parsed.Scheme, true
	case "PHP_URL_HOST":
		return parsed.Hostname(), true
	case "PHP_URL_USER":
		return parsed.User.Username(), true
	case "PHP_URL_PATH":
		return parsed.Path, true
	case "PHP_URL_QUERY":
		return parsed.RawQuery, true
	case "PHP_URL_FRAGMENT":
		return parsed.Fragment, true
	default:
		return "", false
	}
}

// lookupEnv is env($key) over env: the variable cast as Laravel's Env::get
// casts it, and whether it is set.
func lookupEnv(env environment, key string) (any, bool) {
	raw, found := env.lookup(key)
	if !found {
		return nil, false
	}

	return castEnv(raw), true
}

// castEnv mirrors Laravel's env() coercion of common string values.
func castEnv(raw string) any {
	switch strings.ToLower(raw) {
	case phpLitTrue, "(true)":
		return true
	case phpLitFalse, "(false)":
		return false
	case phpLitNull, "(null)":
		return nil
	case "empty", "(empty)":
		return ""
	default:
	}

	if phpQuoted(raw, phpQuotedMinLen) {
		return raw[1 : len(raw)-1]
	}

	return raw
}

// phpQuotedMinLen is the shortest quoted string: just the two quotes.
const phpQuotedMinLen = 2

// phpQuoted reports whether s is at least minLen bytes and opens and closes
// with the same single or double quote.
func phpQuoted(s string, minLen int) bool {
	return len(s) >= minLen && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0]
}

// identString returns the value of an *ast.Identifier node.
func identString(node ast.Vertex) string {
	if id, ok := node.(*ast.Identifier); ok {
		return string(id.Value)
	}

	return ""
}

// nameString extracts a dotted/plain name from a Name/NamePart node.
func nameString(node ast.Vertex) string {
	switch name := node.(type) {
	case *ast.Name:
		var parts []string

		for _, part := range name.Parts {
			if namePart, isPart := part.(*ast.NamePart); isPart {
				parts = append(parts, string(namePart.Value))
			}
		}

		return strings.Join(parts, "\\")
	case *ast.NamePart:
		return string(name.Value)
	default:
		return ""
	}
}

// unquotePHP strips quotes from a PHP string literal token and unescapes the
// minimal set of escapes that appear in config files.
func unquotePHP(lit string) string {
	if !phpQuoted(lit, phpQuotedMinLen) {
		return lit
	}

	inner := lit[1 : len(lit)-1]
	if lit[0] == '\'' {
		inner = strings.ReplaceAll(inner, `\'`, `'`)
		inner = strings.ReplaceAll(inner, `\\`, `\`)

		return inner
	}

	unescape := strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n", `\t`, "\t", `\r`, "\r")

	return unescape.Replace(inner)
}
