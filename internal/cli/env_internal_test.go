package cli

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

func TestLoadAppFailsOnAnEnvFilePhpdotenvRejects(t *testing.T) {
	t.Parallel()

	root := laraveltest.App(t, laraveltest.Files{laravel.DotEnv: "APP_NAME=Acme\nDB_HOST=db host\n"})
	want := filepath.Join(root, laravel.DotEnv) + ": invalid env file: line 2: unexpected whitespace"

	env := newEnv(testHost(t, false, nil, new(fakeServer).serve))
	env.dir = root

	_, err := env.loadApp()
	if !errors.Is(err, laravel.ErrInvalidEnvFile) || !strings.Contains(err.Error(), want) {
		t.Errorf("loadApp = %v, want %q", err, want)
	}

	got := runWith(t, testHost(t, false, nil, new(fakeServer).serve), "-C", root, configName)
	if got.exit != exitFailure || !strings.Contains(got.stderr, want) {
		t.Errorf("config: exit = %d, stderr = %q; want exit %d with %q", got.exit, got.stderr, exitFailure, want)
	}
}

func TestLoadAppWatchesTheEnvFileAppEnvSelects(t *testing.T) {
	t.Parallel()

	staging := laravel.SpecificEnvFile(stagingEnv)
	root := laraveltest.App(t, laraveltest.Files{laravel.DotEnv: "APP_NAME=Acme\n", staging: "APP_NAME=Staging\n"})

	env := newEnv(testHost(t, false, map[string]string{"APP_ENV": stagingEnv}, new(fakeServer).serve))
	env.dir = root

	app, err := env.loadApp()
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(app.include, staging) {
		t.Errorf("watches %q, want %s, which APP_ENV selects", app.include, staging)
	}
}
