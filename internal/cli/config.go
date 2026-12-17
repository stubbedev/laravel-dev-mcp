package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/version"
)

const (
	configName   = "config"
	checkFlag    = "check"
	schemaFlag   = "schema"
	configIndent = "  "
)

var errCheckAndSchema = errors.New("--" + checkFlag + " and --" + schemaFlag + " cannot be combined")

type configFlags struct {
	check  bool
	schema bool
}

type effectiveConfig struct {
	devconfig.Config

	Serve detectedServe `json:"serve"`
	Queue detectedQueue `json:"queue"`
	WS    detectedWS    `json:"ws"`
	Files []string      `json:"files"`
}

type detectedQueue struct {
	devconfig.Queue
	detection

	// Routes is the connections the queue connection's jobs run on: itself,
	// or those a failover connection lists.
	Routes      []queue.Route `json:"routes,omitzero"`
	RoutesError string        `json:"routes_error,omitzero"`
}

type detectedServe struct {
	devconfig.Serve
	detection

	Server string `json:"server"`
	Port   int    `json:"port,omitzero"`
}

type detectedWS struct {
	devconfig.WS
	detection

	Server string `json:"server,omitzero"`
	Port   int    `json:"port,omitzero"`
}

type detection struct {
	DetectedFrom string `json:"detected_from,omitzero"`
	Error        string `json:"error,omitzero"`
}

func newConfigCmd(env *Env) *cobra.Command {
	var flags configFlags

	cmd := new(cobra.Command)
	cmd.Use = configName
	cmd.Short = "Print the effective " + devconfig.FileName + " with detection"
	cmd.Long = "Print the configuration every command runs with, as JSON: " + devconfig.FileName + ", the --env " +
		"overlay and the local overlay merged over the defaults, the server serve and ws would pick and what " +
		"decided it, the queue connections the queue's jobs run on (itself, or each connection a failover connection " +
		"lists, with how laraveld runs its workers), the queue groups of " + queue.HorizonConfigFile() + " merged over " +
		queue.HorizonPackageConfigFile() + " (alone when the config is not published) when " + devconfig.FileName +
		" sets none and the app has " + laravel.HorizonPackage + ", and the files read. Nothing is started.\n\n" +
		"--" + checkFlag + " only validates the files and exits 0, or 2 with the file, line, column and JSON " +
		"pointer of the first error. --" + schemaFlag + " prints the JSON schema the files are validated against; editors " +
		"validate " + devconfig.FileName + " against it when its first line is the yaml-language-server " +
		"modeline " + codeSpan + devconfig.Modeline + codeSpan + "."
	cmd.Example = "  " + version.Name + " " + configName + "\n" +
		"  " + version.Name + " " + configName + " --env testing\n" +
		"  " + version.Name + " " + configName + " --" + checkFlag + "\n" +
		"  " + version.Name + " " + configName + " --" + schemaFlag + " > " + devconfig.SchemaFile
	cmd.Args = noArgs
	cmd.RunE = func(cmd *cobra.Command, _ []string) error { return flags.run(cmd, env) }

	flags.register(cmd.Flags())

	return cmd
}

func (f *configFlags) register(flags *pflag.FlagSet) {
	flags.BoolVar(&f.check, checkFlag, false, "only validate the configuration files; exit 0 or 2")
	flags.BoolVar(&f.schema, schemaFlag, false, "print the JSON schema of "+devconfig.FileName)
}

func (f *configFlags) run(cmd *cobra.Command, env *Env) error {
	switch {
	case f.check && f.schema:
		return usageError(cmd, errCheckAndSchema)
	case f.schema:
		return printSchema(env)
	case f.check:
		return checkConfig(env)
	default:
		return printConfig(env)
	}
}

func printSchema(env *Env) error {
	schema, err := devconfig.SchemaJSON()
	if err != nil {
		return fmt.Errorf("generate the schema: %w", err)
	}

	return env.Output().Result(json.RawMessage(schema), func(w io.Writer) { _, _ = w.Write(schema) })
}

func checkConfig(env *Env) error {
	root, err := env.Root()
	if err != nil {
		return err
	}

	_, files, err := devconfig.Load(root, env.EnvName())
	if err != nil {
		return fmt.Errorf("load %s: %w", devconfig.FileName, err)
	}

	if len(files) == 0 {
		env.Output().Statusf("no %s; detection and defaults apply", devconfig.FileName)

		return nil
	}

	env.Output().Statusf("valid: %s", strings.Join(files, ", "))

	return nil
}

func printConfig(env *Env) error {
	app, err := env.loadApp()
	if err != nil {
		return err
	}

	effective := effectiveConfig{
		Config: app.cfg,
		Serve:  detectServe(env, app),
		Queue:  detectQueue(app),
		WS:     detectWS(env, app),
		Files:  append([]string{}, app.files...),
	}

	indented, err := json.MarshalIndent(effective, "", configIndent)
	if err != nil {
		return fmt.Errorf("encode the configuration: %w", err)
	}

	return env.Output().Result(effective, func(w io.Writer) { _, _ = fmt.Fprintf(w, "%s\n", indented) })
}

func detectServe(env *Env, app loadedApp) detectedServe {
	plan, err := planServe(env, app, configuredServe(app.cfg.Serve))

	return detectedServe{
		Serve:     app.cfg.Serve,
		detection: newDetection(plan.reason, err),
		Server:    plan.profile.Name,
		Port:      plan.options.Port,
	}
}

func detectQueue(app loadedApp) detectedQueue {
	cfg, from, err := app.groups.Config()
	if err != nil {
		return withRoutes(app, detectedQueue{
			Queue: app.cfg.Queue, detection: newDetection("", err), Routes: nil, RoutesError: "",
		})
	}

	return withRoutes(app, detectedQueue{Queue: cfg, detection: newDetection(from, nil), Routes: nil, RoutesError: ""})
}

func withRoutes(app loadedApp, detected detectedQueue) detectedQueue {
	resolved, err := queue.Resolve(app.project, queue.ConnectionName(app.project, detected.Connection))
	if err != nil {
		detected.RoutesError = err.Error()

		return detected
	}

	detected.Routes = resolved.Routes()

	return detected
}

func detectWS(env *Env, app loadedApp) detectedWS {
	plan, err := chooseAndPlanWS(env, app, stackWS())

	return detectedWS{
		WS:        app.cfg.WS,
		detection: newDetection(plan.reason, err),
		Server:    plan.server.Name,
		Port:      plan.options.Port,
	}
}

func newDetection(from string, err error) detection {
	if err != nil {
		return detection{DetectedFrom: "", Error: err.Error()}
	}

	return detection{DetectedFrom: from, Error: ""}
}
