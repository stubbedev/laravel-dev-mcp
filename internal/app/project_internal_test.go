package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const fakePHPScript = "#!/bin/sh\nprintf '%s' \"$(basename \"$0\") $*\"\n"

func writeFakePHP(t *testing.T, name string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)

	err := os.WriteFile(path, []byte(fakePHPScript), 0o700) //nolint:gosec // G306: the fake php must be executable
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func testToolEnv(t *testing.T) toolEnv {
	t.Helper()

	return newToolEnv(Config{DocsURL: "", AuthToken: "", StateHome: testfs.ShortTempDir(t)})
}

func toolCallIn(t *testing.T, root string, environ map[string]string) (context.Context, *mcp.CallToolRequest) {
	t.Helper()

	env := testToolEnv(t)
	env.getenv = func(key string) string { return environ[key] }
	env.processEnv = func(key string) (string, bool) {
		value, set := environ[key]

		return value, set
	}

	req := new(mcp.CallToolRequest)
	req.Extra = new(mcp.RequestExtra)
	req.Extra.Header = http.Header{rootHeaderNames()[0]: {root}}

	return ctxWithToolEnv(t.Context(), env), req
}

func runArtisanTool(t *testing.T, root string, environ map[string]string) (string, error) {
	t.Helper()

	ctx, req := toolCallIn(t, root, environ)

	result, err := artisan(ctx, req, map[string]any{"command": "about"})
	if err != nil {
		return "", err
	}

	if len(result.Content) != 1 {
		t.Fatalf("result = %+v, want one text block", result)
	}

	return result.Content[0].Text, nil
}

func TestArtisanToolRunsThePHPOfTheConfigFile(t *testing.T) {
	t.Parallel()

	php := writeFakePHP(t, "fake-php")
	root := laraveltest.App(t, laraveltest.Files{devconfig.FileName: "php: [" + php + "]\n"})

	got, err := runArtisanTool(t, root, nil)
	if err != nil {
		t.Fatal(err)
	}

	if want := "fake-php artisan about"; !strings.Contains(got, want) {
		t.Errorf("artisan ran %q, want %q", got, want)
	}
}

func TestArtisanToolPrefersThePHPEnvOverTheConfigFile(t *testing.T) {
	t.Parallel()

	root := laraveltest.App(t, laraveltest.Files{devconfig.FileName: "php: [" + writeFakePHP(t, "file-php") + "]\n"})

	got, err := runArtisanTool(t, root, map[string]string{devconfig.PHPEnv: writeFakePHP(t, "env-php")})
	if err != nil {
		t.Fatal(err)
	}

	if want := "env-php artisan about"; !strings.Contains(got, want) {
		t.Errorf("artisan ran %q, want %q", got, want)
	}
}

func TestToolErrorNamesTheInvalidConfigFile(t *testing.T) {
	t.Parallel()

	root := laraveltest.App(t, laraveltest.Files{devconfig.FileName: "php: php\nserve:\n  wrokers: 2\n"})

	_, err := runArtisanTool(t, root, nil)
	if err == nil {
		t.Fatal("artisan ran with an invalid config file")
	}

	for _, want := range []string{filepath.Join(root, devconfig.FileName) + ":3:3", "/serve/wrokers"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestToolCallsFailOnAnEnvFilePhpdotenvRejects(t *testing.T) {
	t.Parallel()

	root := laraveltest.App(t, laraveltest.Files{laravel.DotEnv: "APP_NAME=Acme\nAPP_URL='http://acme.test\n"})

	_, err := runArtisanTool(t, root, nil)
	if want := filepath.Join(root, laravel.DotEnv) + ": invalid env file: line 2: missing closing quote"; !errors.Is(
		err, laravel.ErrInvalidEnvFile,
	) || !strings.Contains(err.Error(), want) {
		t.Errorf("artisan tool = %v, want %q", err, want)
	}
}
