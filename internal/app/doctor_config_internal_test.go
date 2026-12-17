package app

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	validConfig   = "serve:\n  workers: 3\n"
	invalidConfig = "serve:\n  wrokers: 3\n"
)

func TestConfigFileCheck(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		content string
		status  string
		detail  string
	}{
		{name: "no file", content: "", status: statusOK, detail: "no " + devconfig.FileName},
		{name: "valid", content: validConfig, status: statusOK, detail: devconfig.FileName},
		{name: "invalid", content: invalidConfig, status: statusError, detail: "/serve/wrokers"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if testCase.content != "" {
				testfs.Write(t, filepath.Join(dir, devconfig.FileName), testCase.content)
			}

			_, files, err := devconfig.Load(dir, "")

			got := configFileCheck(files, err)
			if got.Name != doctorCheckConfigFile || got.Status != testCase.status ||
				!strings.Contains(got.Detail, testCase.detail) {
				t.Errorf("got %+v, want status %s with %q in the detail", got, testCase.status, testCase.detail)
			}
		})
	}
}

func doctorChecks(t *testing.T, root, php string, args map[string]any) map[string]doctorCheck {
	t.Helper()

	ctx, req := toolCallIn(t, root, map[string]string{devconfig.PHPEnv: php})

	result, err := doctor(ctxWithFormat(ctx, formatJSON), req, args)
	if err != nil {
		t.Fatal(err)
	}

	var report struct {
		Checks []doctorCheck `json:"checks"`
	}

	err = json.Unmarshal([]byte(result.Content[0].Text), &report)
	if err != nil {
		t.Fatalf("decode %+v: %v", result, err)
	}

	checks := map[string]doctorCheck{}
	for _, check := range report.Checks {
		checks[check.Name] = check
	}

	return checks
}

func TestDoctorValidatesTheOverlayOfItsEnv(t *testing.T) {
	t.Parallel()

	overlay := "laraveld.testing.yaml"
	root := laraveltest.App(t, laraveltest.Files{
		devconfig.FileName: validConfig,
		overlay:            invalidConfig,
	})

	live := doctorChecks(t, root, writeFakePHP(t, "php"), map[string]any{doctorArgAudit: false})
	if got := live[doctorCheckConfigFile]; got.Status != statusOK {
		t.Errorf("without env: %+v, want ok", got)
	}

	withEnv := doctorChecks(t, root, writeFakePHP(t, "php"), map[string]any{doctorArgAudit: false, "env": "testing"})

	got := withEnv[doctorCheckConfigFile]
	if want := filepath.Join(root, overlay) + ":2:3: /serve/wrokers"; got.Status != statusError ||
		!strings.Contains(got.Detail, want) {
		t.Errorf("env testing: %+v, want an error with %q", got, want)
	}

	if migrations := withEnv[doctorCheckMigrations]; migrations.Status != statusSkip ||
		!strings.Contains(migrations.Detail, devconfig.FileName) {
		t.Errorf("migrations: %+v, want skipped for the invalid %s", migrations, devconfig.FileName)
	}
}

func writeRecordingPHP(t *testing.T, record string) string {
	t.Helper()

	php := filepath.Join(t.TempDir(), "php")

	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + record + "\n"

	err := os.WriteFile(php, []byte(script), 0o700) //nolint:gosec // G306: the fake php must be executable
	if err != nil {
		t.Fatal(err)
	}

	return php
}

func TestDoctorRunsNoPHPUnderAnInvalidConfig(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		config string
		valid  bool
	}{
		{name: "valid", config: validConfig, valid: true},
		{name: "invalid", config: invalidConfig, valid: false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			root := laraveltest.App(t, laraveltest.Files{
				devconfig.FileName:    testCase.config,
				laravel.DotEnv:        "DB_CONNECTION=dynamic\n",
				"config/database.php": "<?php\nreturn ['default' => env('DB_CONNECTION'), 'connections' => []];\n",
			})
			record := filepath.Join(t.TempDir(), "ran")
			php := writeRecordingPHP(t, record)

			checks := doctorChecks(t, root, php, map[string]any{doctorArgAudit: false})

			ran, err := os.ReadFile(record) //nolint:gosec // G304: record is the test's own temp file
			if testCase.valid {
				if !strings.Contains(string(ran), "tinker") {
					t.Errorf("php ran %q (%v), want the database check's tinker fallback", ran, err)
				}

				return
			}

			if !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("php ran %q (%v), want no PHP under an invalid %s", ran, err, devconfig.FileName)
			}

			for _, name := range []string{keyDatabase, doctorCheckMigrations, doctorCheckWorkers} {
				if got := checks[name]; got.Status != statusSkip ||
					!strings.Contains(got.Detail, doctorCheckConfigFile) {
					t.Errorf("%s: %+v, want skipped pointing at %s", name, got, doctorCheckConfigFile)
				}
			}
		})
	}
}
