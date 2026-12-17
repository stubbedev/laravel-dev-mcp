package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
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
