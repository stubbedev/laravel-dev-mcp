package laravel

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/stubbedev/laraveld/internal/testfs"
)

// makeApp writes a minimal Laravel-ish app with a given app name and one
// composer package, returning its root.
func makeApp(t *testing.T, name, pkg string) string {
	t.Helper()
	dir := t.TempDir()
	testfs.Mkdir(t, filepath.Join(dir, "config"))
	testfs.Write(t, filepath.Join(dir, ".env"), "APP_NAME="+name+"\n")
	testfs.Write(t, filepath.Join(dir, "config", "app.php"),
		`<?php return ['name' => env('APP_NAME', 'def')];`)
	testfs.Write(t, filepath.Join(dir, "composer.lock"),
		`{"packages":[{"name":"`+pkg+`","version":"v1.0.0"}],"packages-dev":[]}`)

	return dir
}

// TestNoCrossContamination hammers two distinct roots concurrently and asserts
// each call only ever sees its own project's data. Run with -race.
func TestNoCrossContamination(t *testing.T) {
	t.Parallel()

	alphaRoot := makeApp(t, "Alpha", "vendor/alpha")
	bravoRoot := makeApp(t, "Bravo", "vendor/bravo")

	cache := NewCache()

	var group sync.WaitGroup
	for i := range 200 {
		group.Go(func() {
			root, wantName, wantPkg := alphaRoot, "Alpha", "vendor/alpha"
			if i%2 == 1 {
				root, wantName, wantPkg = bravoRoot, "Bravo", "vendor/bravo"
			}

			checkOwnProject(t, cache, root, wantName, wantPkg)
		})
	}

	group.Wait()
}

// checkOwnProject asserts root resolves to its own app name and package, and
// never to the other root's package.
func checkOwnProject(t *testing.T, cache *Cache, root, wantName, wantPkg string) {
	t.Helper()

	proj, err := New(root, Options{EnvName: "", PHP: nil, Cache: cache, ProcessEnv: nil})
	if err != nil {
		t.Errorf("root %s: %v", root, err)

		return
	}

	cv, err := proj.Config("app.name")
	if err != nil || !cv.Found || cv.Value != wantName {
		t.Errorf("root %s: config name = %v (found=%v err=%v), want %s", root, cv.Value, cv.Found, err, wantName)
	}

	if proj.Env("APP_NAME", "") != wantName {
		t.Errorf("root %s: env name mismatch", root)
	}

	if !proj.HasPackage(wantPkg) {
		t.Errorf("root %s: missing own package %s", root, wantPkg)
	}

	otherPkg := "vendor/bravo"
	if wantPkg == otherPkg {
		otherPkg = "vendor/alpha"
	}

	if proj.HasPackage(otherPkg) {
		t.Errorf("root %s: leaked other root's package %s", root, otherPkg)
	}
}

// TestCacheInvalidation verifies a Project built after .env is edited reads
// the edit through the shared cache (size/mtime change busts the cache).
func TestCacheInvalidation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Mkdir(t, filepath.Join(dir, "config"))
	testfs.Write(t, filepath.Join(dir, "config", "app.php"),
		`<?php return ['name' => env('APP_NAME', 'def')];`)
	env := filepath.Join(dir, ".env")
	cache := NewCache()
	project := func() *Project {
		return newProject(t, dir, Options{EnvName: "", PHP: nil, Cache: cache, ProcessEnv: nil})
	}

	testfs.Write(t, env, "APP_NAME=First\n")

	if cv, _ := project().Config("app.name"); cv.Value != "First" {
		t.Fatalf("got %v, want First", cv.Value)
	}

	testfs.Write(t, env, "APP_NAME=SecondLonger\n")

	if cv, _ := project().Config("app.name"); cv.Value != "SecondLonger" {
		t.Fatalf("after edit got %v, want SecondLonger", cv.Value)
	}
}
