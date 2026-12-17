package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/ws"
	"github.com/stubbedev/laraveld/version"
)

const (
	wsName    = stack.WSName
	debugFlag = "debug"
	wsScheme  = "ws://"
)

type wsFlags struct {
	host    string
	port    int
	debug   bool
	noWatch watchSwitch
}

type wsRequest struct {
	host     string
	port     int
	portKeys []string
	debug    bool
	extra    []string
}

type wsPlan struct {
	server  ws.Server
	reason  string
	options ws.Options
	command supervisedCommand
}

func newWSCmd(env *Env) *cobra.Command {
	var flags wsFlags

	cmd := new(cobra.Command)
	cmd.Use = wsName + " [flags] [-- extra server args...]"
	cmd.Short = "Run the app's websocket server and restart it on change"
	cmd.Long = "Run the app's websocket server as its own process group and restart it on every code, .env or " +
		"dependency change, and after a crash with a growing delay. Connected clients reconnect by themselves.\n\n" +
		"The server is ws.run from " + devconfig.FileName + ", with {host} and {port} replaced and the port in $" +
		serve.PortVar + ", else Laravel Reverb when laravel/reverb is installed.\n" +
		"The host is --" + hostFlag + ", else " + ws.HostEnv + ", else " + defaultHost + ". The port is --" +
		portFlag + ", else $" + serve.PortVar + ", else " + ws.PortEnv + ", else " + strconv.Itoa(ws.DefaultPort) +
		"; both set where the server listens, not REVERB_PORT that clients connect to. Under " + upName + ", $" +
		serve.PortVar + " is " + serveName + "'s port, so " + wsName + " skips it. " +
		devconfig.PHPEnv + " overrides the PHP command."
	cmd.Example = "  " + version.Name + " " + wsName + "\n" +
		"  " + version.Name + " " + wsName + " --" + portFlag + " 6001 --" + debugFlag + "\n" +
		"  " + version.Name + " " + wsName + " -- --hostname=localhost"
	cmd.Args = extraServerArgs
	cmd.RunE = func(cmd *cobra.Command, args []string) error { return flags.run(cmd, env, args) }

	flags.register(cmd.Flags())

	return cmd
}

func (f *wsFlags) register(flags *pflag.FlagSet) {
	flags.StringVar(&f.host, hostFlag, "",
		"the address to listen on; when unset, "+ws.HostEnv+", else "+defaultHost)
	flags.IntVar(
		&f.port,
		portFlag,
		0,
		"the port to listen on; when unset, $"+serve.PortVar+", else "+ws.PortEnv+", else "+strconv.Itoa(
			ws.DefaultPort,
		),
	)
	flags.BoolVar(&f.debug, debugFlag, false, "run Reverb with debug output")
	f.noWatch.register(flags, noWatchUsage)
}

func (f *wsFlags) run(cmd *cobra.Command, env *Env, extra []string) error {
	app, err := env.loadApp()
	if err != nil {
		return err
	}

	plan, err := planWS(env, app, wsRequest{
		host:     f.host,
		port:     f.port,
		portKeys: wsPortKeys(),
		debug:    f.debug,
		extra:    extra,
	})
	if err != nil {
		return err
	}

	return runPart(
		cmd.Context(),
		env,
		partRun{root: app.root, command: wsName, watching: f.noWatch.of(app), part: plan.part()},
	)
}

func configuredWS() wsRequest {
	return wsRequest{host: "", port: 0, portKeys: wsPortKeys(), debug: false, extra: nil}
}

func stackWS() wsRequest {
	return wsRequest{host: "", port: 0, portKeys: stackWSPortKeys(), debug: false, extra: nil}
}

func wsPortKeys() []string { return slices.Concat([]string{serve.PortVar}, stackWSPortKeys()) }

func stackWSPortKeys() []string { return []string{ws.PortEnv} }

func planWS(env *Env, app loadedApp, req wsRequest) (wsPlan, error) {
	options, err := req.options(app)
	if err != nil {
		return wsPlan{}, invalid(err)
	}

	server, reason, err := ws.Detect(app.project, app.cfg.WS, options)

	switch {
	case errors.Is(err, ws.ErrNotFound):
		return wsPlan{}, notFound(err)
	case errors.Is(err, ws.ErrNoDebug):
		return wsPlan{}, invalid(fmt.Errorf("--%s: %w", debugFlag, err))
	case err != nil:
		return wsPlan{}, fmt.Errorf("choose the websocket server: %w", err)
	}

	return wsPlan{
		server:  server,
		reason:  reason,
		options: options,
		command: supervisedCommand{
			name:     wsName,
			spec:     childSpec(env, app.root, slices.Concat(server.Argv, req.extra), server.Env),
			groups:   env.process.groups,
			onChange: nil,
			grace:    defaultGrace,
		},
	}, nil
}

func (r wsRequest) options(app loadedApp) (ws.Options, error) {
	port, err := resolvePort(r.port, app.env, r.portKeys, ws.DefaultPort)
	if err != nil {
		return ws.Options{}, err
	}

	return ws.Options{
		Host:  cmp.Or(r.host, app.env(ws.HostEnv), defaultHost),
		Port:  port,
		PHP:   app.php,
		Debug: r.debug,
	}, nil
}

func (p wsPlan) part() plannedPart {
	state := rundir.Starting(wsName)
	state.Host, state.Port, state.Profile = p.options.Host, p.options.Port, p.server.Name
	state.URL = wsScheme + p.options.Address()

	return plannedPart{
		parts: []rundir.Part{state},
		run: func(ctx context.Context, outputs partOutputs, feed stack.Feed) error {
			return p.run(ctx, outputs(wsName), feed)
		},
	}
}

func (p wsPlan) run(ctx context.Context, out Output, feed stack.Feed) error {
	out.Statusf("serving websockets with %s on %s%s, %s (%s)", p.server.Name, wsScheme, p.options.Address(),
		changePhrase(serve.Restart), p.reason)

	return p.command.run(ctx, out, feed)
}
