package app

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/testfs"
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
		{name: "valid", content: "serve:\n  workers: 3\n", status: statusOK, detail: devconfig.FileName},
		{name: "invalid", content: "serve:\n  wrokers: 3\n", status: statusError, detail: "/serve/wrokers"},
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

func doctorChecks(t *testing.T, root string, args map[string]any) map[string]doctorCheck {
	t.Helper()

	ctx, req := toolCallIn(t, root, map[string]string{devconfig.PHPEnv: writeFakePHP(t, "php")})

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
		devconfig.FileName: "serve:\n  workers: 3\n",
		overlay:            "serve:\n  wrokers: 3\n",
	})

	live := doctorChecks(t, root, map[string]any{"audit": false})
	if got := live[doctorCheckConfigFile]; got.Status != statusOK {
		t.Errorf("without env: %+v, want ok", got)
	}

	withEnv := doctorChecks(t, root, map[string]any{"audit": false, "env": "testing"})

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
