package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

func missingConfigNote(t *testing.T, proj *laravel.Project, key string) string {
	t.Helper()

	res, err := projectConfigValue(ctxWithFormat(t.Context(), formatJSON), proj, key)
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

	return note
}

const missingConfigName = "missing"

func TestConfigValueOfAMissingFileNamesTheAppAndFrameworkPaths(t *testing.T) {
	t.Parallel()

	note := missingConfigNote(t, testProject(t, t.TempDir()), missingConfigName+".key")

	paths := laravel.ConfigFilePaths(missingConfigName)
	for _, path := range []string{paths.App, paths.Framework} {
		if !strings.Contains(note, path) {
			t.Errorf("note = %q, want it to name %s", note, path)
		}
	}
}

func TestConfigValueOfAMissingPackageConfigNamesThePackagePath(t *testing.T) {
	t.Parallel()

	note := missingConfigNote(t, testProject(t, t.TempDir()), "horizon.defaults")

	for _, path := range laravel.ConfigFilePaths("horizon").Files() {
		if !strings.Contains(note, path) {
			t.Errorf("note = %q, want it to name %s", note, path)
		}
	}
}

func TestConfigValueOfAMissingFileWithoutFrameworkMergeNamesOnlyTheAppPath(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.Files{
		laravel.BootstrapAppFile: `<?php return Application::configure(basePath: dirname(__DIR__))
    ->create()
    ->dontMergeFrameworkConfiguration();`,
	})

	note := missingConfigNote(t, proj, missingConfigName+".key")

	paths := laravel.ConfigFilePaths(missingConfigName)
	if !strings.Contains(note, paths.App) {
		t.Errorf("note = %q, want it to name %s", note, paths.App)
	}

	if strings.Contains(note, paths.Framework) {
		t.Errorf("note = %q names %s, which an app without the framework merge never reads", note, paths.Framework)
	}
}
