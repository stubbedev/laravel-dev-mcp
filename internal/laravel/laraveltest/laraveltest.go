// Package laraveltest builds Laravel apps on disk for tests.
package laraveltest

import (
	"embed"
	"maps"
	"path"
	"path/filepath"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const artisanScript = "<?php\n"

// packagesDir holds verbatim copies of the config files composer packages
// ship, at <package>/config/<name>.php as an app's own.
const packagesDir = "packages"

//go:embed packages
var packageFiles embed.FS

// Files are an app's files by path relative to its root, slash separated.
type Files map[string]string

// App writes files below a new temporary directory, next to an artisan file
// that makes it a Laravel app root, and returns the root.
func App(t *testing.T, files Files) string {
	t.Helper()

	root := t.TempDir()
	tree := Files{laravel.ArtisanFile: artisanScript}
	maps.Copy(tree, files)
	testfs.WriteTree(t, root, tree)

	return root
}

// Project is the live-environment Project of App(t, files).
func Project(t *testing.T, files Files) *laravel.Project {
	t.Helper()

	return New(t, App(t, files), laravel.Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})
}

// New is laravel.New(root, opts), failing the test when it errors.
func New(t *testing.T, root string, opts laravel.Options) *laravel.Project {
	t.Helper()

	project, err := laravel.New(root, opts)
	if err != nil {
		t.Fatal(err)
	}

	return project
}

// FrameworkConfig is PackageConfig of laravel/framework (11+).
func FrameworkConfig(t *testing.T, names ...string) Files {
	t.Helper()

	return PackageConfig(t, laravel.FrameworkPackage, names...)
}

// PackageConfig is the named config files (without .php) that the composer
// package pkg ships, where an app with pkg installed has them below vendor.
func PackageConfig(t *testing.T, pkg string, names ...string) Files {
	t.Helper()

	files := make(Files, len(names))

	for _, name := range names {
		configFile := path.Join(packagesDir, pkg, filepath.ToSlash(laravel.ConfigFilePaths(name).App))

		src, err := packageFiles.ReadFile(configFile)
		if err != nil {
			t.Fatalf("%s config %s: %v", pkg, name, err)
		}

		files[filepath.ToSlash(laravel.VendorConfigFile(pkg, name))] = string(src)
	}

	return files
}
