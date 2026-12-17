package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/stubbedev/laraveld/internal/watchshare"
	"github.com/stubbedev/laraveld/version"
)

const (
	watcherName    = "__watch"
	watcherLogMode = 0o600
	watcherDirMode = 0o700
)

func newWatcherCmd() *cobra.Command {
	cmd := new(cobra.Command)
	cmd.Use = watcherName + " <request>"
	cmd.Short = "Share one watch of the app's files between commands"
	cmd.Long = "Watch the files the JSON request names and serve the changes on its unix socket until no " +
		"subscriber has been connected for " + watchshare.Linger.String() + ". " + version.Name +
		" starts this itself; it is not meant to be run by hand."
	cmd.Example = "  " + version.Name + " " + watcherName + ` '{"options":{...},"place":{...}}'`
	cmd.Hidden = true
	cmd.Args = cobra.ExactArgs(1)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		var req watchshare.Request

		err := json.Unmarshal([]byte(args[0]), &req)
		if err != nil {
			return fmt.Errorf("read the watch request: %w", err)
		}

		return watchshare.Serve(cmd.Context(), req, watchshare.Linger)
	}

	return cmd
}

func spawnWatcher(req watchshare.Request) (<-chan error, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find %s's own executable: %w", version.Name, err)
	}

	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode the watch request: %w", err)
	}

	err = os.MkdirAll(filepath.Dir(req.Place.Log), watcherDirMode)
	if err != nil {
		return nil, fmt.Errorf("create the directory of %s: %w", req.Place.Log, err)
	}

	log, err := os.OpenFile(req.Place.Log, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, watcherLogMode)
	if err != nil {
		return nil, fmt.Errorf("open the watcher log: %w", err)
	}

	//nolint:gosec,noctx // argv is laraveld's own executable; the watcher outlives this command and its context
	cmd := exec.Command(executable, watcherName, string(encoded))
	cmd.Dir = string(os.PathSeparator)
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = new(syscall.SysProcAttr)
	cmd.SysProcAttr.Setsid = true

	startErr := cmd.Start()

	closeErr := log.Close()
	if closeErr != nil {
		closeErr = fmt.Errorf("close the watcher log: %w", closeErr)
	}

	if startErr != nil {
		return nil, errors.Join(fmt.Errorf("start %s %s: %w", executable, watcherName, startErr), closeErr)
	}

	exited := make(chan error, 1)

	go func() { exited <- cmd.Wait() }()

	return exited, closeErr
}
