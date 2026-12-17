package devconfig

import (
	"errors"
	"testing"
)

func TestCacheReloadsWhenAFileChanges(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cache := NewCache()

	load := func(want int) {
		t.Helper()

		cfg, _, err := cache.Load(root, "staging")
		if err != nil {
			t.Fatal(err)
		}

		if cfg.Serve.Workers != want {
			t.Errorf("serve.workers = %d, want %d", cfg.Serve.Workers, want)
		}
	}

	load(Defaults().Serve.Workers)

	writeConfig(t, root, FileName, "serve:\n  workers: 3\n")
	load(3)

	writeConfig(t, root, envFileName("staging"), "serve:\n  workers: 40\n")
	load(40)

	writeConfig(t, root, envFileName("staging"), "serve:\n  workers: 5\n")
	load(5)

	misnamed := writeConfig(t, root, envFileStem(localEnv)+".yml", "serve:\n  workers: 6\n")

	_, _, err := cache.Load(root, "staging")

	cfgErr, ok := errors.AsType[*Error](err)
	if !ok || cfgErr.File != misnamed || !errors.Is(err, errMisnamed) {
		t.Errorf("got %v, want the misnamed %s refused", err, misnamed)
	}
}

func TestCacheKeepsEnvironmentsApart(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeConfig(t, root, FileName, "serve:\n  workers: 3\n")
	writeConfig(t, root, envFileName("testing"), "serve:\n  workers: 4\n")

	cache := NewCache()

	for envName, want := range map[string]int{"": 3, "testing": 4} {
		cfg, _, err := cache.Load(root, envName)
		if err != nil || cfg.Serve.Workers != want {
			t.Errorf("env %q: serve.workers = %d, %v; want %d", envName, cfg.Serve.Workers, err, want)
		}
	}
}
