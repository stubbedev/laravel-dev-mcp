package app

import (
	"encoding/json"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

func TestAppInfoReportsAppDebugAsTheBooleanTheAppReads(t *testing.T) {
	t.Parallel()

	for env, want := range map[string]bool{"APP_DEBUG=true\n": true, "APP_DEBUG=false\n": false, "": false} {
		root := laraveltest.App(t, laraveltest.Files{laravel.DotEnv: env, "config/app.php": appDebugConfig})
		ctx, req := toolCallIn(t, root, nil)

		res, err := appInfo(ctxWithFormat(ctx, formatJSON), req)
		if err != nil {
			t.Fatal(err)
		}

		var info map[string]any

		err = json.Unmarshal([]byte(res.Content[0].Text), &info)
		if err != nil {
			t.Fatalf("decode %s: %v", res.Content[0].Text, err)
		}

		if got, isBool := info["app_debug"].(bool); !isBool || got != want {
			t.Errorf("app_debug with %q = %#v, want %v", env, info["app_debug"], want)
		}
	}
}
