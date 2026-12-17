package app

import (
	"reflect"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
)

func TestChannelLogPaths(t *testing.T) {
	t.Parallel()

	channels := map[string]any{
		string(logStack): map[string]any{
			laravel.DriverKey: string(logStack),
			"channels":        []any{string(logSingle), string(logDaily)},
		},
		string(logSingle): map[string]any{
			laravel.DriverKey: string(logSingle),
			keyPath:           "/app/storage/logs/laravel.log",
		},
		string(logDaily): map[string]any{laravel.DriverKey: string(logDaily), keyPath: "/app/storage/logs/app.log"},
		"syslog":         map[string]any{laravel.DriverKey: "syslog"},
	}

	got := channelLogPaths(channels, string(logStack), map[string]bool{})

	want := []string{"/app/storage/logs/laravel.log", "/app/storage/logs/app.log"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stack: got %v want %v", got, want)
	}

	if p := channelLogPaths(channels, "syslog", map[string]bool{}); p != nil {
		t.Fatalf("non-file channel should yield no paths, got %v", p)
	}

	if p := channelLogPaths(channels, "missing", map[string]bool{}); p != nil {
		t.Fatalf("unknown channel should yield no paths, got %v", p)
	}
}

func TestChannelLogPathsCycle(t *testing.T) {
	t.Parallel()

	// A stack that references itself must terminate.
	channels := map[string]any{
		"stack":  map[string]any{laravel.DriverKey: string(logStack), "channels": []any{"stack", "single"}},
		"single": map[string]any{laravel.DriverKey: string(logSingle), keyPath: "/x/laravel.log"},
	}

	got := channelLogPaths(channels, "stack", map[string]bool{})
	if !reflect.DeepEqual(got, []string{"/x/laravel.log"}) {
		t.Fatalf("cycle: got %v", got)
	}
}

func TestDailyGlob(t *testing.T) {
	t.Parallel()

	if g := dailyGlob("/logs/laravel.log"); g != "/logs/laravel-*.log" {
		t.Fatalf("got %q", g)
	}
}
