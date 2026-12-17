package laravel

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stubbedev/laraveld/internal/testfs"
)

func TestPHPStringCastsAsPHPDoes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		value any
		want  string
	}{
		{value: nil, want: ""},
		{value: false, want: ""},
		{value: true, want: "1"},
		{value: "text", want: "text"},
		{value: int64(-42), want: "-42"},
		{value: 1.0, want: "1"},
		{value: 0.1, want: "0.1"},
		{value: 0.1 + 0.2, want: "0.3"},
		{value: 2.5, want: "2.5"},
		{value: math.Copysign(0, -1), want: "-0"},
		{value: 99999999999999.0, want: "99999999999999"},
		{value: 1e14, want: "1.0E+14"},
		{value: 1e15, want: "1.0E+15"},
		{value: 1e20, want: "1.0E+20"},
		{value: -1e20, want: "-1.0E+20"},
		{value: 123456789012345678.0, want: "1.2345678901235E+17"},
		{value: 147160567471805.0, want: "1.4716056747180E+14"},
		{value: 100000000000005.0, want: "1.0000000000000E+14"},
		{value: 283397636472095.0, want: "2.833976364721E+14"},
		{value: 0.0001, want: "0.0001"},
		{value: 0.00001, want: "1.0E-5"},
		{value: 1.5e-7, want: "1.5E-7"},
		{value: 5e-324, want: "4.9406564584125E-324"},
		{value: math.Inf(1), want: "INF"},
		{value: math.Inf(-1), want: "-INF"},
		{value: math.NaN(), want: "NAN"},
		{value: []any{"x"}, want: "Array"},
		{value: map[string]any{"a": int64(1)}, want: "Array"},
	}

	for _, test := range cases {
		if got := PHPString(test.value); got != test.want {
			t.Errorf("PHPString(%#v) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestConfigEval(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Mkdir(t, filepath.Join(dir, "config"))
	testfs.Write(t, filepath.Join(dir, ".env"), "APP_NAME=\"Acme\"\nDB_PORT=5544\nDEBUG_FLAG=true\n")
	testfs.Write(t, filepath.Join(dir, "config", "app.php"), `<?php
return [
    'name' => env('APP_NAME', 'Laravel'),
    'fallback' => env('MISSING', 'def'),
    'debug' => env('DEBUG_FLAG', false),
    'port' => env('DB_PORT', 3306),
    'url' => 'http://' . env('HOST', 'localhost') . '/app',
    'mode' => env('APP_ENV', null) ? 'set' : 'unset',
    'nested' => ['a' => 1, 'b' => ['c' => true]],
    'list' => ['x', 'y', 'z'],
    'storage' => storage_path('framework'),
];
`)

	proj := testProject(t, dir)

	cv, err := proj.Config("app.name")
	if err != nil || !cv.Found || cv.Value != "Acme" {
		t.Fatalf("app.name: got %v found=%v err=%v", cv.Value, cv.Found, err)
	}

	want := map[string]any{
		"fallback":   "def",
		"debug":      true,
		"port":       "5544",
		"url":        "http://localhost/app",
		"mode":       "unset",
		"nested.b.c": true,
		"storage":    filepath.Join(dir, "storage", "framework"),
	}
	for key, wantVal := range want {
		if got, _ := proj.Config("app." + key); !reflect.DeepEqual(got.Value, wantVal) {
			t.Errorf("app.%s = %#v, want %#v", key, got.Value, wantVal)
		}
	}

	if cv, _ := proj.Config("app.does.not.exist"); cv.Found {
		t.Error("missing key should not be found")
	}
}

func TestEvalLossyDetection(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Mkdir(t, filepath.Join(dir, "config"))
	testfs.Write(t, filepath.Join(dir, "config", "static.php"), `<?php return ['a' => 1, 'b' => 2];`)
	testfs.Write(t, filepath.Join(dir, "config", "dynamic.php"), `<?php $extra = []; return ['a' => 1, ...$extra];`)
	proj := testProject(t, dir)

	if cv, _ := proj.Config("static.a"); cv.Lossy {
		t.Error("static config should not be lossy")
	}

	if cv, _ := proj.Config("dynamic.a"); !cv.Lossy {
		t.Error("config with a spread must be flagged lossy (so the PHP fallback runs)")
	}
}

// testProject is a Project on dir's live environment with a fresh cache.
func testProject(t *testing.T, dir string) *Project {
	t.Helper()

	return newProject(t, dir, Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})
}

// newProject is New(root, opts), failing the test when it errors.
func newProject(t *testing.T, root string, opts Options) *Project {
	t.Helper()

	project, err := New(root, opts)
	if err != nil {
		t.Fatal(err)
	}

	return project
}

// Syntax past the parser's 8.1 grammar must mark the eval lossy so the config
// tool resolves the key through PHP instead of returning a mangled value.
func TestConfigNewerSyntaxIsLossy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		src   string
		lossy bool
	}{
		{name: "php 8.1", src: `<?php return ['name' => env('APP_NAME', 'x')];`, lossy: false},
		{
			name:  "php 8.5 pipe",
			src:   `<?php return ['name' => env('APP_NAME', 'x') |> trim(...), 'b' => 'c'];`,
			lossy: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			testfs.Mkdir(t, filepath.Join(dir, "config"))
			testfs.Write(t, filepath.Join(dir, "config", "app.php"), test.src)

			value, err := testProject(t, dir).Config("app.name")
			if err != nil {
				t.Fatalf("config: %v", err)
			}

			if value.Lossy != test.lossy {
				t.Errorf("Lossy = %v, want %v", value.Lossy, test.lossy)
			}
		})
	}
}

// Expressions lifted from Laravel's stock config files, which must evaluate
// statically (and exactly) rather than fall through to PHP.
func TestConfigStockExpressions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Mkdir(t, filepath.Join(dir, "config"))
	testfs.Write(
		t,
		filepath.Join(dir, ".env"),
		"APP_NAME=\"My App\"\nAPP_ENV=local\nLOG_STACK=single,daily\nAPP_URL=https://shop.test:8443/\n",
	)
	testfs.Write(t, filepath.Join(dir, "config", "stock.php"), `<?php
use Illuminate\Support\Str;
return [
    'cache_prefix' => env('CACHE_PREFIX', Str::slug((string) env('APP_NAME', 'laravel')).'-cache-'),
    'redis_prefix' => env('REDIS_PREFIX', Str::slug(env('APP_NAME', 'laravel'), '_').'_database_'),
    'log_stack' => explode(',', (string) env('LOG_STACK', 'single')),
    'url' => rtrim(env('APP_URL', 'http://localhost'), '/').'/storage',
    'host' => env('MAIL_EHLO_DOMAIN', parse_url((string) env('APP_URL', 'http://localhost'), PHP_URL_HOST)),
    'options' => array_filter(['ca' => env('MYSQL_ATTR_SSL_CA'), 'keep' => 'x']),
    'is_local' => env('APP_ENV') ? 'yes' : 'no',
    'not_debug' => ! env('APP_DEBUG', false),
    'lifetime' => (int) env('SESSION_LIFETIME', '120'),
    'missing' => 'pre-'.env('NOPE').'-post',
];
`)

	proj := testProject(t, dir)

	want := map[string]any{
		"cache_prefix": "my-app-cache-",
		"redis_prefix": "my_app_database_",
		"log_stack":    []any{"single", "daily"},
		"url":          "https://shop.test:8443/storage",
		"host":         "shop.test",
		"options":      map[string]any{"keep": "x"},
		"is_local":     "yes",
		"not_debug":    true,
		"lifetime":     int64(120),
		"missing":      "pre--post",
	}
	for key, wantVal := range want {
		got, err := proj.Config("stock." + key)
		if err != nil || !got.Found {
			t.Errorf("stock.%s: found=%v err=%v", key, got.Found, err)

			continue
		}

		if !reflect.DeepEqual(got.Value, wantVal) {
			t.Errorf("stock.%s = %#v, want %#v", key, got.Value, wantVal)
		}

		if got.Lossy {
			t.Errorf("stock.%s: Lossy = true, want every stock expression resolved statically", key)
		}
	}
}

func TestConfigUnknownExpressionIsLossy(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Mkdir(t, filepath.Join(dir, "config"))
	testfs.Write(
		t,
		filepath.Join(dir, "config", "app.php"),
		`<?php return ['tz' => Carbon::now()->timezoneName, 'b' => 'c'];`,
	)

	cv, err := testProject(t, dir).Config("app.b")
	if err != nil {
		t.Fatal(err)
	}

	if !cv.Lossy {
		t.Error("Lossy = false for a method call, want true")
	}
}

func TestStrSlug(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in, sep, want string
		ok            bool
	}{
		{in: "Laravel", sep: "_", want: "laravel", ok: true},
		{in: "My App", sep: "-", want: "my-app", ok: true},
		{in: "My_App  Name", sep: "-", want: "my-app-name", ok: true},
		{in: "my-app", sep: "_", want: "my_app", ok: true},
		{in: "user@host!", sep: "-", want: "user-at-host", ok: true},
		{in: "--Edge--", sep: "-", want: "edge", ok: true},
		{in: "Café", sep: "-", want: "", ok: false},
	}
	for _, test := range tests {
		got, ok := strSlug(test.in, test.sep)
		if ok != test.ok || got != test.want {
			t.Errorf("strSlug(%q, %q) = %q, %v; want %q, %v", test.in, test.sep, got, ok, test.want, test.ok)
		}
	}
}

func TestConfigStringAccessorsKeepAnEmptyStringAndNull(t *testing.T) {
	t.Parallel()

	const (
		def  = "def"
		name = "acme"
	)

	dir := t.TempDir()
	testfs.Mkdir(t, filepath.Join(dir, "config"))
	testfs.Write(t, filepath.Join(dir, "config", "app.php"), `<?php
return [
    'name' => '`+name+`',
    'empty' => '',
    'null' => null,
    'unset_env' => env('LARAVELD_TEST_UNSET'),
    'port' => 8080,
    'off' => false,
    'on' => true,
    'huge' => 2e20,
    'nested' => ['a' => 1],
    'list' => ['x'],
];
`)

	proj := testProject(t, dir)

	tests := []struct {
		key       string
		wantValue string
		wantFound bool
		wantOr    string
	}{
		{key: "app.name", wantValue: name, wantFound: true, wantOr: name},
		{key: "app.empty", wantValue: "", wantFound: true, wantOr: ""},
		{key: "app.port", wantValue: "8080", wantFound: true, wantOr: "8080"},
		{key: "app.null", wantValue: "", wantFound: true, wantOr: ""},
		{key: "app.off", wantValue: "", wantFound: true, wantOr: ""},
		{key: "app.on", wantValue: "1", wantFound: true, wantOr: "1"},
		{key: "app.huge", wantValue: "2.0E+20", wantFound: true, wantOr: "2.0E+20"},
		{key: "app.unset_env", wantValue: "", wantFound: true, wantOr: ""},
		{key: "app.missing", wantValue: "", wantFound: false, wantOr: def},
		{key: "app.nested", wantValue: "", wantFound: false, wantOr: def},
		{key: "app.list", wantValue: "", wantFound: false, wantOr: def},
		{key: "nofile.key", wantValue: "", wantFound: false, wantOr: def},
	}
	for _, test := range tests {
		value, found := proj.LookupConfigString(test.key)
		if value != test.wantValue || found != test.wantFound {
			t.Errorf("LookupConfigString(%q) = %q, %t; want %q, %t",
				test.key, value, found, test.wantValue, test.wantFound)
		}

		if got := proj.ConfigStringOr(test.key, def); got != test.wantOr {
			t.Errorf("ConfigStringOr(%q) = %q, want %q", test.key, got, test.wantOr)
		}
	}
}

func TestConfigViaPHPFindsAKeySetToNull(t *testing.T) {
	t.Parallel()

	cases := []struct {
		reply string
		want  ConfigValue
	}{
		{reply: `{"found":true,"value":null}`, want: ConfigValue{Value: nil, Found: true, Lossy: false}},
		{reply: `{"found":false,"value":null}`, want: ConfigValue{Value: nil, Found: false, Lossy: false}},
		{reply: `{"found":true,"value":"x"}`, want: ConfigValue{Value: "x", Found: true, Lossy: false}},
	}

	for _, testCase := range cases {
		php := filepath.Join(t.TempDir(), "php")
		testfs.Write(t, php, "#!/bin/sh\nprintf '%s\\n' '"+testCase.reply+"'\n")

		err := os.Chmod(php, 0o700) //nolint:gosec // G302: the fake php must be executable
		if err != nil {
			t.Fatal(err)
		}

		proj := newProject(t, t.TempDir(), Options{EnvName: "", PHP: []string{php}, Cache: nil, ProcessEnv: nil})

		got, err := proj.ConfigViaPHP(t.Context(), "app.key")
		if err != nil || !reflect.DeepEqual(got, testCase.want) {
			t.Errorf("reply %s: ConfigViaPHP = %+v, %v; want %+v", testCase.reply, got, err, testCase.want)
		}
	}
}
