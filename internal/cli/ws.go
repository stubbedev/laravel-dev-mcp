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
	"github.com/stubbedev/laraveld/internal/procgroup"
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
	portVars []string
	debug    bool
	extra    []string
}

type wsPlan struct {
	server  ws.Server
	reason  string
	options ws.Options
	command supervisedCommand
	specAt  func(ws.Options) procgroup.Spec
	listen  func(rundir.Part) listening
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
		"The host is --" + hostFlag + ", else " + ws.HostKey + " from a published " + ws.ConfigFile() + ", else " +
		ws.HostEnv + ", else " + serve.DefaultHost + " (not the 0.0.0.0 default of Reverb's own config). The port is --" +
		portFlag + ", else $" + serve.PortVar + ", else " + ws.PortKey + " (" + ws.ConfigFile() +
		" over Reverb's own config), else " + ws.PortEnv + ", else " + strconv.Itoa(ws.DefaultPort) +
		"; ws.run reads only the environment keys. Both set where the server listens, not REVERB_PORT that " +
		"clients connect to. Under " + upName + ", $" +
		serve.PortVar + " is " + serveName + "'s port, so " + wsName + " skips it. " +
		devconfig.PHPEnv + " overrides the PHP command.\n" + lazyHelp()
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
		"the address to listen on; when unset, "+ws.HostKey+" from a published "+ws.ConfigFile()+", else "+
			ws.HostEnv+", else "+serve.DefaultHost)
	flags.IntVar(&f.port, portFlag, 0, "the port to listen on; when unset, $"+serve.PortVar+", else "+ws.PortKey+
		", else "+ws.PortEnv+", else "+strconv.Itoa(ws.DefaultPort))
	flags.BoolVar(&f.debug, debugFlag, false, "run Reverb with debug output")
	f.noWatch.register(flags, noWatchUsage)
}

func (f *wsFlags) run(cmd *cobra.Command, env *Env, extra []string) error {
	app, err := env.loadApp()
	if err != nil {
		return err
	}

	err = checkPortFlag(f.port)
	if err != nil {
		return invalid(err)
	}

	plan, err := chooseAndPlanWS(env, app, wsRequest{
		host:     f.host,
		port:     f.port,
		portVars: wsPortVars(),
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
	return wsRequest{host: "", port: 0, portVars: wsPortVars(), debug: false, extra: nil}
}

func stackWS() wsRequest {
	return wsRequest{host: "", port: 0, portVars: nil, debug: false, extra: nil}
}

func wsPortVars() []string { return []string{serve.PortVar} }

func chooseAndPlanWS(env *Env, app loadedApp, req wsRequest) (wsPlan, error) {
	choice, err := ws.Choose(app.project, app.cfg.WS)

	switch {
	case errors.Is(err, ws.ErrNotFound):
		return wsPlan{}, notFound(err)
	case err != nil:
		return wsPlan{}, fmt.Errorf("choose the websocket server: %w", err)
	}

	return planWS(env, app, choice, req)
}

func planWS(env *Env, app loadedApp, choice ws.Choice, req wsRequest) (wsPlan, error) {
	options, err := req.options(app, choice.ListenKeys)
	if err != nil {
		return wsPlan{}, invalid(err)
	}

	server, err := choice.Server(options)
	if err != nil {
		return wsPlan{}, invalid(fmt.Errorf("--%s: %w", debugFlag, err))
	}

	specAt := func(o ws.Options) procgroup.Spec {
		return childSpec(env, app.root, slices.Concat(choice.Argv(o), req.extra), choice.Env(o))
	}

	return wsPlan{
		server:  server,
		reason:  choice.Reason,
		options: options,
		command: supervisedCommand{
			name:     wsName,
			spec:     specAt(options),
			groups:   env.process.groups,
			clock:    env.process.clock,
			onChange: nil,
			grace:    defaultGrace,
			starter:  nil,
		},
		specAt: specAt,
		listen: func(state rundir.Part) listening { return env.listening(app, state, app.cfg.WS.Lazy) },
	}, nil
}

func (r wsRequest) options(app loadedApp, keys serve.ListenKeys) (ws.Options, error) {
	port, err := resolvePort(r.port, keys.Lookup(app.env), slices.Concat(r.portVars, keys.PortEnv), ws.DefaultPort)
	if err != nil {
		return ws.Options{}, err
	}

	return ws.Options{
		Host:  cmp.Or(r.host, keys.Host(app.env), serve.DefaultHost),
		Port:  port,
		PHP:   app.php,
		Debug: r.debug,
	}, nil
}

func (p wsPlan) part() plannedPart {
	state := rundir.Starting(wsName)
	state.Host, state.Port, state.Profile = p.options.Host, p.options.Port, p.server.Name
	state.URL = wsScheme + p.options.Address()

	return p.listen(state).part(func(server serve.Listen) partRunner {
		at := p.at(server)

		return func(ctx context.Context, outputs partOutputs, feed stack.Feed) error {
			return at.run(ctx, outputs(wsName), feed)
		}
	})
}

func (p wsPlan) at(server serve.Listen) wsPlan {
	p.options.Listen = server
	p.command.spec = p.specAt(p.options)

	return p
}

func (p wsPlan) run(ctx context.Context, out Output, feed stack.Feed) error {
	out.Statusf("serving websockets with %s on %s%s, %s (%s)", p.server.Name, wsScheme, p.options.Address(),
		changePhrase(serve.Restart), p.reason)

	return p.command.run(ctx, out, feed)
}
