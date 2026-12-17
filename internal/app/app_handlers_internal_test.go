package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
)

func TestConfigValueOfAMissingFileNamesTheAppAndFrameworkPaths(t *testing.T) {
	t.Parallel()

	const file = "missing"

	res, err := projectConfigValue(ctxWithFormat(t.Context(), formatJSON), testProject(t.TempDir()), file+".key")
	if err != nil {
		t.Fatal(err)
	}

	var out map[string]any

	err = json.Unmarshal([]byte(res.Content[0].Text), &out)
	if err != nil {
		t.Fatalf("decode %s: %v", res.Content[0].Text, err)
	}

	note, isString := out[keyNote].(string)
	if !isString {
		t.Fatalf("no %s in %s", keyNote, res.Content[0].Text)
	}

	paths := laravel.ConfigFilePaths(file)
	for _, path := range []string{paths.App, paths.Framework} {
		if !strings.Contains(note, path) {
			t.Errorf("note = %q, want it to name %s", note, path)
		}
	}
}
