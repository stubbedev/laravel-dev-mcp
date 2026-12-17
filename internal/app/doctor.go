package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/dbconn"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/rundir"
)

// doctor.go runs cheap, local "why isn't this working" checks: missing
// .env/APP_KEY, .env keys absent vs .env.example, stale caches that silently
// ignore source edits, database connectivity, pending migrations, and
// known-vulnerable composer packages. Every check degrades to a clear
// skip/error rather than failing the whole call.

const (
	doctorCheckEnvFile     = "env_file"
	doctorCheckEnvKeys     = "env_keys"
	doctorCheckConfigFile  = "config_file"
	doctorCheckEnvironment = "environment"
	doctorCheckMigrations  = "migrations"
	doctorCheckAudit       = "composer_audit"
	doctorArgAudit         = "audit"
	doctorCacheTimeLayout  = "2006-01-02 15:04"
	doctorSlowChecksNumber = 4
)

type doctorCheck struct {
	Name   string `json:"check"`
	Status string `json:"status"` // ok | warn | error | skip
	Detail string `json:"detail,omitempty"`
}

func doctor(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	env, err := toolEnvFromCtx(ctx)
	if err != nil {
		return toolResult{}, err
	}

	root, err := resolveRoot(ctx, req)
	if err != nil {
		return toolResult{}, err
	}

	envName := argString(args, "env")

	cfg, files, cfgErr := env.configs.Load(root, envName)
	if cfgErr != nil {
		cfg = devconfig.Defaults()
	}

	probesOf := doctorProbesWithoutPHP
	if cfgErr == nil {
		probesOf = func(proj *laravel.Project) doctorProbes { return newDoctorProbes(proj, cfg.Queue) }
	}

	app, err := doctorAppOf(ctx, env, root, envName, cfg.PHP, probesOf)
	if err != nil {
		return toolResult{}, err
	}

	checks := slices.Concat(app.env, []doctorCheck{configFileCheck(files, cfgErr)}, doctorCacheChecks(root))
	checks = append(checks, doctorSlowChecks(ctx, root, app.probes, args)...)

	return jsonResult(ctx, struct {
		Root   string        `json:"root"`
		Checks []doctorCheck `json:"checks"`
	}{root, checks}), nil
}

// doctorApp is what doctor checks of the app under its environment: the
// checks of its env files and the probes that need it.
type doctorApp struct {
	env    []doctorCheck
	probes doctorProbes
}

// doctorAppOf loads the app at root for envName, running artisan under php,
// and probes it with probesOf. An env file phpdotenv rejects is the env file
// check's error, and the probes, which need the environment, skip.
func doctorAppOf(
	ctx context.Context,
	env toolEnv,
	root, envName string,
	php devconfig.Command,
	probesOf func(*laravel.Project) doctorProbes,
) (doctorApp, error) {
	proj, err := env.project(root, envName, php)
	if errors.Is(err, laravel.ErrInvalidEnvFile) {
		return doctorApp{
			env:    []doctorCheck{{doctorCheckEnvFile, statusError, err.Error()}},
			probes: doctorProbesSkipped(errDoctorNoEnv),
		}, nil
	}

	if err != nil {
		return doctorApp{}, err
	}

	return doctorApp{env: doctorEnvChecks(ctx, proj), probes: probesOf(proj)}, nil
}

var (
	errDoctorNoPHP = errors.New(
		"needs the PHP command of a valid " + devconfig.FileName + " (see the " + doctorCheckConfigFile + " check)",
	)
	errDoctorNoEnv = errors.New("needs a valid env file (see the " + doctorCheckEnvFile + " check)")
)

type doctorProbes struct {
	database   func(context.Context) doctorCheck
	migrations func(context.Context) doctorCheck
	workers    func(context.Context) doctorCheck
}

func newDoctorProbes(proj *laravel.Project, configured devconfig.Queue) doctorProbes {
	return doctorProbes{
		database:   func(ctx context.Context) doctorCheck { return databaseCheck(ctx, proj) },
		migrations: func(ctx context.Context) doctorCheck { return migrationsCheck(ctx, proj) },
		workers:    doctorWorkersProbe(proj, backlogOf(proj, configured)),
	}
}

func backlogOf(proj *laravel.Project, configured devconfig.Queue) backlogReader {
	resolved, _, err := queue.DetectGroups(proj, configured).Config()
	if err != nil {
		return func(context.Context) (queueBacklog, error) {
			return queueBacklog{}, fmt.Errorf("plan the backlog probe: %w", err)
		}
	}

	return probeBacklog(proj, resolved)
}

func doctorProbesWithoutPHP(proj *laravel.Project) doctorProbes {
	probes := doctorProbesSkipped(errDoctorNoPHP)
	probes.workers = doctorWorkersProbe(proj, func(context.Context) (queueBacklog, error) {
		return queueBacklog{}, errDoctorNoPHP
	})

	return probes
}

// doctorProbesSkipped skips every probe for reason.
func doctorProbesSkipped(reason error) doctorProbes {
	skip := func(name string) func(context.Context) doctorCheck {
		return func(context.Context) doctorCheck { return doctorCheck{name, statusSkip, reason.Error()} }
	}

	return doctorProbes{
		database:   skip(keyDatabase),
		migrations: skip(doctorCheckMigrations),
		workers:    skip(doctorCheckWorkers),
	}
}

// doctorEnvChecks covers the env file Laravel loads, its keys vs
// .env.example, APP_KEY and the environment summary.
func doctorEnvChecks(ctx context.Context, proj *laravel.Project) []doctorCheck {
	var checks []doctorCheck

	_, err := os.Stat(proj.Path(proj.EnvFileName()))
	if err != nil {
		checks = append(checks, doctorCheck{
			doctorCheckEnvFile, statusError,
			proj.EnvFileName() + " missing — copy " + laravel.EnvExample + ", then `php artisan key:generate`",
		})
	} else {
		checks = append(checks, doctorCheck{doctorCheckEnvFile, statusOK, ""})
		checks = append(checks, envKeysCheck(proj)...)
	}

	if proj.Env("APP_KEY", "") == "" {
		checks = append(checks, doctorCheck{"app_key", statusError, "APP_KEY empty — run `php artisan key:generate`"})
	} else {
		checks = append(checks, doctorCheck{"app_key", statusOK, ""})
	}

	return append(checks, doctorEnvironmentCheck(ctx, proj))
}

// doctorEnvironmentCheck sums up APP_ENV, ? when it is unset, and
// config('app.debug') as true or false, false when it is unset, as appDebug
// reads it: a warning when it could only be read statically, an error when
// it could not be read.
func doctorEnvironmentCheck(ctx context.Context, proj *laravel.Project) doctorCheck {
	summary := "APP_ENV=" + proj.EnvOr("APP_ENV", "?") + " " + appDebugKey

	debug, note, err := appDebug(ctx, proj)
	if err != nil {
		return doctorCheck{doctorCheckEnvironment, statusError, summary + ": " + err.Error()}
	}

	summary += "=" + strconv.FormatBool(debug)
	if note != "" {
		return doctorCheck{doctorCheckEnvironment, statusWarn, summary + ". " + note}
	}

	return doctorCheck{doctorCheckEnvironment, statusOK, summary}
}

// envKeysCheck flags keys present in .env.example but absent from the env
// file Laravel loads — the classic "pulled a branch that added a config var"
// trap. No check when there is no .env.example to compare against.
func envKeysCheck(proj *laravel.Project) []doctorCheck {
	example, err := proj.EnvFile(laravel.EnvExample)
	if err != nil {
		return []doctorCheck{{doctorCheckEnvKeys, statusError, err.Error()}}
	}

	if len(example) == 0 {
		return nil
	}

	env, err := proj.EnvFile(proj.EnvFileName())
	if err != nil {
		return []doctorCheck{{doctorCheckEnvKeys, statusError, err.Error()}}
	}

	var missing []string

	for key := range example {
		if _, ok := env[key]; !ok {
			missing = append(missing, key)
		}
	}

	if len(missing) == 0 {
		return []doctorCheck{{doctorCheckEnvKeys, statusOK, ""}}
	}

	slices.Sort(missing)

	return []doctorCheck{
		{
			doctorCheckEnvKeys, statusWarn,
			"in " + laravel.EnvExample + " but missing from " + proj.EnvFileName() + ": " + strings.Join(missing, ", "),
		},
	}
}

// configFileCheck validates laraveld.yaml and its overlays for the doctor
// call's environment, as every laraveld command reads them.
func configFileCheck(files []string, err error) doctorCheck {
	if err != nil {
		return doctorCheck{doctorCheckConfigFile, statusError, err.Error()}
	}

	if len(files) == 0 {
		return doctorCheck{
			doctorCheckConfigFile,
			statusOK,
			"no " + devconfig.FileName + "; detection and defaults apply",
		}
	}

	return doctorCheck{doctorCheckConfigFile, statusOK, "valid: " + strings.Join(files, ", ")}
}

// doctorCacheChecks flags stale caches: a present cache file silently
// overrides later source/.env edits in dev — the classic "my change does
// nothing" trap.
func doctorCacheChecks(root string) []doctorCheck {
	cacheDir := filepath.Join(root, "bootstrap", "cache")
	checks := []doctorCheck{
		cacheCheck("config", filepath.Join(cacheDir, "config.php"), "config:clear"),
		cacheCheck("event", filepath.Join(cacheDir, "events.php"), "event:clear"),
	}

	routes, _ := filepath.Glob(filepath.Join(cacheDir, "routes*.php"))
	if len(routes) == 0 {
		return append(checks, doctorCheck{"route_cache", statusOK, ""})
	}

	return append(checks, cacheCheck("route", routes[0], "route:clear"))
}

// doctorSlowChecks runs the checks that wait on the network or boot PHP
// concurrently; each writes only its own slot, keeping the report order.
func doctorSlowChecks(
	ctx context.Context,
	root string,
	probes doctorProbes,
	args map[string]any,
) []doctorCheck {
	runAudit := !has(args, doctorArgAudit) || argBool(args, doctorArgAudit)

	var (
		slow  [doctorSlowChecksNumber]doctorCheck
		group sync.WaitGroup
	)

	group.Go(func() { slow[0] = probes.database(ctx) })
	group.Go(func() { slow[1] = probes.migrations(ctx) })
	group.Go(func() {
		if !runAudit {
			slow[2] = doctorCheck{doctorCheckAudit, statusSkip, "disabled (audit=false)"}

			return
		}

		slow[2] = auditCheck(ctx, root)
	})
	group.Go(func() { slow[3] = probes.workers(ctx) })
	group.Wait()

	return slow[:]
}

func doctorWorkersProbe(proj *laravel.Project, backlog backlogReader) func(context.Context) doctorCheck {
	return func(ctx context.Context) doctorCheck { return doctorWorkersCheck(ctx, proj, backlog) }
}

func doctorWorkersCheck(ctx context.Context, proj *laravel.Project, backlog backlogReader) doctorCheck {
	dir, err := runtimeDirOf(ctx, proj)
	if err != nil {
		return doctorCheck{doctorCheckWorkers, statusError, err.Error()}
	}

	status, err := rundir.ReadStatus(dir, proj.Root())
	if err != nil {
		return doctorCheck{doctorCheckWorkers, statusError, err.Error()}
	}

	return queueWorkersCheck(ctx, status, backlog)
}

func databaseCheck(ctx context.Context, proj *laravel.Project) doctorCheck {
	dbConn, err := dbconn.OpenPinged(ctx, proj, "")
	if err != nil {
		return doctorCheck{keyDatabase, statusError, err.Error()}
	}

	_ = dbConn.Close()

	return doctorCheck{keyDatabase, statusOK, ""}
}

// migrationsCheck flags pending migrations: the actual DB schema lags what the
// migrations define — the classic "table/column doesn't exist" after pulling a
// branch.
func migrationsCheck(ctx context.Context, proj *laravel.Project) doctorCheck {
	out, err := proj.Artisan(ctx, "migrate:status")
	if err != nil {
		return doctorCheck{
			doctorCheckMigrations, statusSkip, "could not run migrate:status (needs php + a reachable DB)",
		}
	}

	if pending := countPendingMigrations(out); pending > 0 {
		return doctorCheck{
			doctorCheckMigrations,
			statusWarn,
			fmt.Sprintf("%d pending migration(s) — run `php artisan migrate`", pending),
		}
	}

	return doctorCheck{doctorCheckMigrations, statusOK, ""}
}

// countPendingMigrations counts not-yet-run migrations in `migrate:status`
// output, handling both the modern "<name> ... Pending" format and the legacy
// "| No  | <name> |" table.
func countPendingMigrations(out string) int {
	pending := 0

	for line := range strings.SplitSeq(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, "Pending") || strings.HasPrefix(trimmed, "| No ") {
			pending++
		}
	}

	return pending
}

func cacheCheck(label, path, clearCmd string) doctorCheck {
	name := label + "_cache"

	info, err := os.Stat(path)
	if err != nil {
		return doctorCheck{name, statusOK, ""}
	}

	return doctorCheck{name, statusWarn, label + " is cached (" + filepath.Base(path) + ", " +
		info.ModTime().
			Format(doctorCacheTimeLayout) +
		") — source/.env edits ignored until `php artisan " + clearCmd + "`"}
}

// auditCheck runs `composer audit` against composer.lock and summarizes any
// advisories. composer exits non-zero when advisories exist, but still prints
// the JSON on stdout, so the exit code is ignored.
func auditCheck(ctx context.Context, root string) doctorCheck {
	_, err := exec.LookPath("composer")
	if err != nil {
		return doctorCheck{doctorCheckAudit, statusSkip, "composer not on PATH"}
	}

	_, err = os.Stat(filepath.Join(root, laravel.ComposerLockFile))
	if err != nil {
		return doctorCheck{doctorCheckAudit, statusSkip, "no composer.lock"}
	}

	cmd := exec.CommandContext(ctx, "composer", "audit", "--locked", "--format=json", "--no-interaction")
	cmd.Dir = root
	out, _ := cmd.Output()

	names, ok := parseAuditAdvisories(out)
	if !ok {
		return doctorCheck{doctorCheckAudit, statusSkip, "could not parse composer audit output"}
	}

	if len(names) == 0 {
		return doctorCheck{doctorCheckAudit, statusOK, "no known vulnerabilities"}
	}

	return doctorCheck{
		doctorCheckAudit, statusWarn,
		strconv.Itoa(len(names)) + " vulnerable package(s): " + strings.Join(names, ", "),
	}
}

// parseAuditAdvisories extracts the advisory package names from `composer audit
// --format=json` output. Returns ok=false when the bytes aren't valid audit JSON.
func parseAuditAdvisories(out []byte) ([]string, bool) {
	var res struct {
		Advisories json.RawMessage `json:"advisories"`
	}

	err := json.Unmarshal(out, &res)
	if err != nil || res.Advisories == nil {
		return nil, false
	}

	// PHP encodes an empty array as [], so a clean audit is a list, not a map.
	var byPackage map[string]json.RawMessage

	err = json.Unmarshal(res.Advisories, &byPackage)
	if err != nil {
		var none []json.RawMessage
		if json.Unmarshal(res.Advisories, &none) == nil && len(none) == 0 {
			return []string{}, true
		}

		return nil, false
	}

	return slices.Sorted(maps.Keys(byPackage)), true
}
