package app

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

func TestDoctorEnvironmentKeepsAnEmptyAppEnv(t *testing.T) {
	t.Parallel()

	project := laraveltest.Project(t, laraveltest.Files{laravel.DotEnv: "APP_KEY=base64:k\nAPP_ENV=\n"})

	for _, check := range doctorEnvChecks(project) {
		if check.Name == "environment" {
			if check.Detail != "APP_ENV= APP_DEBUG=?" {
				t.Errorf("environment = %q, want the empty APP_ENV kept and the unset APP_DEBUG as ?", check.Detail)
			}

			return
		}
	}

	t.Error("no environment check")
}

func TestDoctorReportsAnEnvFilePhpdotenvRejects(t *testing.T) {
	t.Parallel()

	root := laraveltest.App(t, laraveltest.Files{laravel.DotEnv: "APP_KEY=base64:k\nAPP_NAME=Acme Shop\n"})
	record := filepath.Join(t.TempDir(), "ran")

	checks := doctorChecks(t, root, writeRecordingPHP(t, record), map[string]any{doctorArgAudit: false})

	want := filepath.Join(root, laravel.DotEnv) + ": invalid env file: line 2: unexpected whitespace"
	if got := checks[doctorCheckEnvFile]; got.Status != statusError || !strings.Contains(got.Detail, want) {
		t.Errorf("%s: %+v, want an error with %q", doctorCheckEnvFile, got, want)
	}

	if got := checks[doctorCheckConfigFile]; got.Status != statusOK {
		t.Errorf("%s: %+v, want ok", doctorCheckConfigFile, got)
	}

	for _, name := range []string{keyDatabase, doctorCheckMigrations, doctorCheckWorkers} {
		if got := checks[name]; got.Status != statusSkip || !strings.Contains(got.Detail, doctorCheckEnvFile) {
			t.Errorf("%s: %+v, want skipped pointing at %s", name, got, doctorCheckEnvFile)
		}
	}

	ran, err := os.ReadFile(record) //nolint:gosec // G304: record is the test's own temp file
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("php ran %q (%v), want no PHP under an invalid %s", ran, err, laravel.DotEnv)
	}
}

func TestDoctorReportsAnEnvExamplePhpdotenvRejects(t *testing.T) {
	t.Parallel()

	project := laraveltest.Project(t, laraveltest.Files{
		laravel.DotEnv:     "APP_KEY=base64:k\n",
		laravel.EnvExample: "APP_KEY=\nAPP_NAME=Acme Shop\n",
	})

	for _, check := range doctorEnvChecks(project) {
		if check.Name == doctorCheckEnvKeys {
			if check.Status != statusError || !strings.Contains(check.Detail, laravel.EnvExample+": invalid env file") {
				t.Errorf("%s = %+v, want the invalid %s", doctorCheckEnvKeys, check, laravel.EnvExample)
			}

			return
		}
	}

	t.Errorf("no %s check", doctorCheckEnvKeys)
}

func TestDoctorComparesTheSelectedEnvFileWithTheExample(t *testing.T) {
	t.Parallel()

	staging := laravel.SpecificEnvFile("staging")
	root := laraveltest.App(t, laraveltest.Files{
		laravel.DotEnv:     "APP_KEY=base64:k\nAPP_NAME=Acme\n",
		staging:            "APP_KEY=base64:k\n",
		laravel.EnvExample: "APP_KEY=\nAPP_NAME=\n",
	})
	project := laraveltest.New(t, root, laravel.Options{EnvName: "staging", PHP: nil, Cache: nil, ProcessEnv: nil})

	for _, check := range doctorEnvChecks(project) {
		if check.Name == doctorCheckEnvKeys {
			want := "missing from " + staging + ": APP_NAME"
			if check.Status != statusWarn || !strings.Contains(check.Detail, want) {
				t.Errorf("%s = %+v, want a warning with %q", doctorCheckEnvKeys, check, want)
			}

			return
		}
	}

	t.Errorf("no %s check", doctorCheckEnvKeys)
}
