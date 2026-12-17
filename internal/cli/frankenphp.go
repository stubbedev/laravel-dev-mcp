package cli

import (
	"fmt"
	"os"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/version"
)

func newFrankenPHPShimCmd(env *Env) *cobra.Command {
	cmd := new(cobra.Command)
	cmd.Use = serve.FrankenPHPShimCommand + " [frankenphp args...]"
	cmd.Short = "Stand in for frankenphp under Octane"
	cmd.Long = "Write the frankenphp run Octane asks for to the file $" + serve.FrankenPHPCaptureEnv +
		" names, and run the frankenphp $" + serve.FrankenPHPBinaryEnv + " names for anything else. " +
		version.Name + " serve starts this through a shim; it is not meant to be run by hand."
	cmd.Example = "  " + version.Name + " " + serve.FrankenPHPShimCommand + " build-info"
	cmd.Hidden = true
	cmd.DisableFlagParsing = true
	cmd.Args = cobra.ArbitraryArgs
	cmd.RunE = func(_ *cobra.Command, args []string) error {
		dir, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("find the working directory: %w", err)
		}

		return serve.Shim{
			Args:    args,
			Getenv:  env.process.getenv,
			Environ: env.process.environ(),
			Dir:     dir,
			Exec:    syscall.Exec,
		}.Run()
	}

	return cmd
}
