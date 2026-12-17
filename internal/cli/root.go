package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/stubbedev/laraveld/version"
)

const suggestionDistance = 2

var (
	errUnknownCommand = errors.New("unknown command")
	errNoCommand      = errors.New("no command given")
)

func newRootCmd(env *Env) *cobra.Command {
	var serve mcpFlags

	root := new(cobra.Command)
	root.Use = version.Name
	root.Short = "Laravel development tooling and MCP server"
	root.Long = version.Name + " is tooling for local Laravel development and an MCP server that exposes it.\n\n" +
		"Without a command and with stdin not a terminal (an MCP client starting it), it serves MCP on stdio\n" +
		"as `" + version.Name + " " + mcpName + "` does; --" + httpFlag + " and --" + httpPathFlag +
		" are accepted here as spellings of `" + version.Name + " " + mcpName + " --" + httpFlag + "`."
	root.Example = "  " + version.Name + " " + mcpName + "\n" +
		"  " + version.Name + " " + mcpName + " --" + httpFlag + "\n" +
		"  " + version.Name + " --version"
	root.Version = versionString()
	root.SilenceErrors = true
	root.SilenceUsage = true
	root.Args = rejectUnknownCommand
	root.SuggestionsMinimumDistance = suggestionDistance
	root.PersistentPreRunE = func(*cobra.Command, []string) error { return env.validate() }
	root.RunE = func(cmd *cobra.Command, _ []string) error { return runWithoutCommand(cmd, env, &serve) }
	root.SetVersionTemplate("{{.Version}}\n")
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageError(cmd, err) })

	env.registerFlags(root.PersistentFlags())
	serve.register(root.Flags())

	root.AddCommand(newConfigCmd(env))
	root.AddCommand(newLogsCmd(env))
	root.AddCommand(newMCPCmd(env))
	root.AddCommand(newQueueCmd(env))
	root.AddCommand(newReapCmd(env))
	root.AddCommand(newWatcherCmd())
	root.AddCommand(newFrankenPHPShimCmd(env))
	root.AddCommand(newRestartCmd(env))
	root.AddCommand(newRunCmd(env))
	root.AddCommand(newServeCmd(env))
	root.AddCommand(newStatusCmd(env))
	root.AddCommand(newStopCmd(env))
	root.AddCommand(newUpCmd(env))
	root.AddCommand(newVersionCmd(env))
	root.AddCommand(newWSCmd(env))
	root.SetHelpCommand(newHelpCmd(env))

	return root
}

func runWithoutCommand(cmd *cobra.Command, env *Env, serve *mcpFlags) error {
	if serve.requested(env.process.getenv) || !env.process.stdinTerminal {
		return serve.run(cmd.Context(), env)
	}

	cmd.SetOut(env.process.stderr)

	err := cmd.Help()
	if err != nil {
		return fmt.Errorf("print help: %w", err)
	}

	return &UsageError{
		Alternatives: nil,
		Hints:        []string{"run `" + version.Name + " " + mcpName + "` to serve MCP on stdio"},
		Err:          errNoCommand,
	}
}

func rejectUnknownCommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}

	return usageError(cmd, fmt.Errorf("%w %q", errUnknownCommand, args[0]), cmd.SuggestionsFor(args[0])...)
}

func noArgs(cmd *cobra.Command, args []string) error {
	err := cobra.NoArgs(cmd, args)
	if err != nil {
		return usageError(cmd, err)
	}

	return nil
}

func usageError(cmd *cobra.Command, err error, alternatives ...string) *UsageError {
	return &UsageError{
		Alternatives: alternatives, Hints: []string{"run `" + cmd.CommandPath() + " --help` for usage"},
		Err: err,
	}
}
