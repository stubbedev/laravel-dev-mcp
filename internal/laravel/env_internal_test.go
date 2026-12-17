package laravel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnvMapOverlay(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name, body string) {
		err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	write(".env", "DB_DATABASE=app\nDB_USERNAME=root\n")
	write(".env.testing", "DB_DATABASE=app_testing\n")
	write("phpunit.xml", `<phpunit><php><env name="DB_HOST" value="127.0.0.1"/></php></phpunit>`)

	cache := NewCache()

	live := New(dir, Options{EnvName: "", PHP: nil, Cache: cache})
	if got := live.EnvMap()["DB_DATABASE"]; got != "app" {
		t.Fatalf("default DB_DATABASE = %q, want app", got)
	}

	env := New(dir, Options{EnvName: "testing", PHP: nil, Cache: cache}).EnvMap()
	if env["DB_DATABASE"] != "app_testing" {
		t.Fatalf(".env.testing overlay: DB_DATABASE = %q", env["DB_DATABASE"])
	}

	if env["DB_HOST"] != "127.0.0.1" {
		t.Fatalf("phpunit overlay: DB_HOST = %q", env["DB_HOST"])
	}

	if env["DB_USERNAME"] != "root" {
		t.Fatalf("base key lost: DB_USERNAME = %q", env["DB_USERNAME"])
	}
}

func TestEnvAccessorsResolveAsEnvDoes(t *testing.T) {
	t.Parallel()

	const (
		def   = "default"
		value = "value"
	)

	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, DotEnv), []byte("EMPTY=\nNULL=null\nBLANK=(empty)\nOFF=false\n"+
		"ZERO=0\nQUOTED=\"'"+value+"'\"\nPLAIN="+value+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	proj := New(dir, Options{EnvName: "", PHP: nil, Cache: nil})

	cases := []struct {
		key   string
		value string
		set   bool
		envOr string
		env   string
	}{
		{key: "UNSET", value: "", set: false, envOr: def, env: def},
		{key: "EMPTY", value: "", set: true, envOr: "", env: def},
		{key: "NULL", value: "", set: true, envOr: "", env: def},
		{key: "BLANK", value: "", set: true, envOr: "", env: def},
		{key: "OFF", value: phpLitFalse, set: true, envOr: phpLitFalse, env: phpLitFalse},
		{key: "ZERO", value: "0", set: true, envOr: "0", env: "0"},
		{key: "QUOTED", value: value, set: true, envOr: value, env: value},
		{key: "PLAIN", value: value, set: true, envOr: value, env: value},
	}

	for _, want := range cases {
		got, set := proj.LookupEnv(want.key)
		if got != want.value || set != want.set {
			t.Errorf("LookupEnv(%s) = %q, %v; want %q, %v", want.key, got, set, want.value, want.set)
		}

		if got := proj.EnvOr(want.key, def); got != want.envOr {
			t.Errorf("EnvOr(%s) = %q, want %q", want.key, got, want.envOr)
		}

		if got := proj.Env(want.key, def); got != want.env {
			t.Errorf("Env(%s) = %q, want %q", want.key, got, want.env)
		}
	}
}

func TestParseDotEnv(t *testing.T) {
	t.Parallel()

	content := "APP_NAME=Laravel\n" +
		"# comment\n" +
		"DB_PASSWORD=\"se cret\"\n" +
		"DB_DATABASE='mydb'\n" +
		"EMPTY=\n" +
		"NOEQ\n"
	env := parseDotEnv([]byte(content))

	checks := map[string]string{
		"APP_NAME":    "Laravel",
		"DB_PASSWORD": "se cret",
		"DB_DATABASE": "mydb",
		"EMPTY":       "",
	}
	for k, want := range checks {
		if env[k] != want {
			t.Errorf("env[%q] = %q, want %q", k, env[k], want)
		}
	}

	if _, ok := env["NOEQ"]; ok {
		t.Error("NOEQ should be skipped")
	}
}

func TestParseDotEnvReadsPastALineOverOneMebibyte(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", 2<<20)

	env := parseDotEnv([]byte("FIRST=1\nCERT=\"" + long + "\"\nLAST='after'\n"))
	if env["FIRST"] != "1" || env["CERT"] != long || env["LAST"] != "after" {
		t.Fatalf(
			"parsed FIRST=%q, CERT of %d bytes, LAST=%q; want every key",
			env["FIRST"],
			len(env["CERT"]),
			env["LAST"],
		)
	}
}
