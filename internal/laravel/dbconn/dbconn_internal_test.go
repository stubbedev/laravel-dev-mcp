package dbconn

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

func TestRebind(t *testing.T) {
	t.Parallel()

	got := PgSQL.Rebind("SELECT id FROM t WHERE a = ? AND b = ?")

	want := "SELECT id FROM t WHERE a = $1 AND b = $2"
	if got != want {
		t.Errorf("rebind pgsql: got %q want %q", got, want)
	}

	if g := MySQL.Rebind("a = ?"); g != "a = ?" {
		t.Errorf("rebind mysql should be unchanged, got %q", g)
	}
}

func TestQuoteIdent(t *testing.T) {
	t.Parallel()

	if got := MySQL.QuoteIdent("we`ird"); got != "`we``ird`" {
		t.Errorf("mysql QuoteIdent = %s", got)
	}

	if got := PgSQL.QuoteIdent(`we"ird`); got != `"we""ird"` {
		t.Errorf("pgsql QuoteIdent = %s", got)
	}
}

// A fresh app with the default sqlite connection has no database file yet;
// opening it creates one (directory included) instead of failing.
func TestOpenCreatesMissingSQLiteFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.MkdirAll(filepath.Join(dir, "config"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "config", "database.php"), []byte(`<?php return [
    'default' => 'sqlite',
    'connections' => ['sqlite' => ['driver' => 'sqlite', 'database' => database_path('database.sqlite')]],
];`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	proj := laraveltest.New(t, dir, laravel.Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})

	sqlDB, err := OpenPinged(t.Context(), proj, "")
	if err != nil {
		t.Fatalf("OpenPinged: %v", err)
	}

	_ = sqlDB.Close()

	_, err = os.Stat(filepath.Join(dir, "database", "database.sqlite"))
	if err != nil {
		t.Errorf("database/database.sqlite not created: %v", err)
	}
}

func TestOpenCastsTheTablePrefixAsPHPDoes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.MkdirAll(filepath.Join(dir, "config"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "config", "database.php"), []byte(`<?php return [
    'default' => 'sqlite',
    'connections' => ['sqlite' => ['driver' => 'sqlite', 'database' => ':memory:', 'prefix' => false]],
];`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	proj := laraveltest.New(t, dir, laravel.Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})

	handle, err := Open(t.Context(), proj, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	_ = handle.Close()

	if handle.Prefix != "" {
		t.Errorf("Prefix of 'prefix' => false = %q, want \"\" as (string) false", handle.Prefix)
	}
}
