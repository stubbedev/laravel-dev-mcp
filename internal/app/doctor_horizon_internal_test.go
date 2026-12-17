package app

import (
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/queue"
)

const horizonTestLock = `{"packages": [{"name": "` + laravel.HorizonPackage + `", "version": "v5.30.0"}], ` +
	`"packages-dev": []}`

func horizonTestProject(t *testing.T, horizonPHP string) *laravel.Project {
	t.Helper()

	return laraveltest.Project(t, laraveltest.Files{
		laravel.ComposerLockFile:  horizonTestLock,
		queue.HorizonConfigFile(): horizonPHP,
		"config/queue.php":        `<?php return ['default' => 'redis', 'connections' => ['sqs' => ['driver' => 'sqs']]];`,
	})
}

func TestDoctorBacklogReadsTheHorizonGroups(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		horizonPHP string
		want       string
	}{
		"the supervisors' connection": {
			horizonPHP: `<?php return ['defaults' => ['s' => ['connection' => 'sqs']]];`,
			want:       `"sqs"`,
		},
		"supervisors laraveld cannot run": {
			horizonPHP: `<?php return ['defaults' => ['a' => ['connection' => 'sqs'], 'b' => ['connection' => 'redis']]];`,
			want:       queue.HorizonConfigFile(),
		},
	}

	for name, test := range cases {
		_, err := backlogOf(horizonTestProject(t, test.horizonPHP), devconfig.Defaults().Queue)(t.Context())
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: backlog error %v, want one naming %s", name, err, test.want)
		}
	}
}
