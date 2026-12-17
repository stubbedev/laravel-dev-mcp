package app

import (
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

func TestDoctorEnvironmentKeepsAnEmptyAppEnv(t *testing.T) {
	t.Parallel()

	project := laraveltest.Project(t, laraveltest.Files{laravel.DotEnv: "APP_KEY=base64:k\nAPP_ENV=\n"})

	for _, check := range doctorEnvChecks(project) {
		if check.Name == "environment" {
			if check.Detail != "APP_ENV= APP_DEBUG=?" {
				t.Errorf("environment = %q, want the empty APP_ENV kept and the unset APP_DEBUG as ?", check.Detail)
			}

			return
		}
	}

	t.Error("no environment check")
}
