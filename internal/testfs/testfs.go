// Package testfs builds file trees for tests.
package testfs

import (
	"os"
	"path/filepath"
	"testing"
)

const (
	dirPerm  = 0o750
	filePerm = 0o600
)

// Mkdir creates the directory p and its parents, failing the test on error.
func Mkdir(t *testing.T, p string) {
	t.Helper()

	err := os.MkdirAll(p, dirPerm)
	if err != nil {
		t.Fatal(err)
	}
}

// Write writes content to the file p, failing the test on error.
func Write(t *testing.T, p, content string) {
	t.Helper()

	err := os.WriteFile(p, []byte(content), filePerm)
	if err != nil {
		t.Fatal(err)
	}
}

// WriteTree writes files below root, creating their directories; the keys
// are paths relative to root, slash separated.
func WriteTree(t *testing.T, root string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		Mkdir(t, filepath.Dir(path))
		Write(t, path, content)
	}
}
