package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/testfs"
)

// testProject is a Project on dir's live environment with a fresh cache.
func testProject(t *testing.T, dir string) *laravel.Project {
	t.Helper()

	return laraveltest.New(t, dir, laravel.Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})
}

func TestResolveActionFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Write(
		t,
		filepath.Join(dir, "composer.json"),
		`{"autoload":{"psr-4":{"App\\":"app/","App\\Http\\":"app/Http/"}}}`,
	)
	testfs.Mkdir(t, filepath.Join(dir, "app", "Http", "Controllers"))
	testfs.Write(
		t,
		filepath.Join(dir, "app", "Http", "Controllers", "FooController.php"),
		"<?php\nclass FooController {\n    public function index() {}\n    public function __invoke() {}\n}\n",
	)

	proj := testProject(t, dir)
	psr4 := psr4Map(proj)

	cases := map[string]string{
		// Longest prefix App\Http\ wins.
		`App\Http\Controllers\FooController@index`: "app/Http/Controllers/FooController.php:3",
		// Invokable -> __invoke.
		`App\Http\Controllers\FooController`: "app/Http/Controllers/FooController.php:4",
		`Closure`:                            "",
		`App\Nope\MissingController@x`:       "", // no such file
	}
	for action, want := range cases {
		if got := resolveActionFile(proj, psr4, action); got != want {
			t.Errorf("resolveActionFile(%q) = %q, want %q", action, got, want)
		}
	}
}

// composer.json may map one PSR-4 prefix to several directories; the first that
// holds the class wins.
func TestResolveActionFilePSR4List(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Write(t, filepath.Join(dir, "composer.json"), `{"autoload":{"psr-4":{"App\\":["src/","app/"]}}}`)
	testfs.Mkdir(t, filepath.Join(dir, "app", "Http"))
	testfs.Write(
		t,
		filepath.Join(dir, "app", "Http", "BarController.php"),
		"<?php\nclass BarController {\n    public function show() {}\n}\n",
	)

	proj := testProject(t, dir)

	got := resolveActionFile(proj, psr4Map(proj), `App\Http\BarController@show`)
	if want := "app/Http/BarController.php:3"; got != want {
		t.Errorf("resolveActionFile = %q, want %q", got, want)
	}
}

// When PHP can't resolve a lossy config, the static value is still returned,
// with a note, instead of an error.
func TestResolveLossyConfigFallsBackToStatic(t *testing.T) {
	t.Parallel()

	proj := testProject(t, t.TempDir()) // no artisan here, so the PHP fallback fails
	static := laravel.ConfigValue{Value: "Static", Found: true, Lossy: true}

	got, note := resolveLossyConfig(t.Context(), proj, "app.name", static)
	if got != static {
		t.Errorf("resolveLossyConfig = %+v; want the static value", got)
	}

	if !strings.Contains(note, "config/app.php") {
		t.Errorf("note = %q, want it to name config/app.php", note)
	}
}

func TestConfigFileOf(t *testing.T) {
	t.Parallel()

	for key, want := range map[string]string{"app.name": "app", "database": "database", "a.b.c": "a"} {
		if got := configFileOf(key); got != want {
			t.Errorf("configFileOf(%q) = %q, want %q", key, got, want)
		}
	}
}
