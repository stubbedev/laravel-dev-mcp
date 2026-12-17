package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/stubbedev/laraveld/internal/reaper"
	"github.com/stubbedev/laraveld/version"
)

const reapName = "__reap"

func newReapCmd(env *Env) *cobra.Command {
	cmd := new(cobra.Command)
	cmd.Use = reapName
	cmd.Short = "Stop the child processes a dead " + version.Name + " left"
	cmd.Long = "Read the process groups " + version.Name + " starts and releases from stdin until it ends, then " +
		"stop every group still running. " + version.Name + " starts this itself; it is not meant to be run by hand."
	cmd.Example = "  " + version.Name + " " + reapName
	cmd.Hidden = true
	cmd.Args = noArgs
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return reaper.Reap(cmd.InOrStdin(), reaper.System{}, env.process.clock)
	}

	return cmd
}

func spawnReaper() (io.WriteCloser, error) {
	executable, err := ownExecutable()
	if err != nil {
		return nil, err
	}

	pipe, err := reaper.Spawn([]string{executable, reapName}, os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("start %s %s: %w", executable, reapName, err)
	}

	return pipe, nil
}

func ownExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("find %s's own executable: %w", version.Name, err)
	}

	return executable, nil
}
