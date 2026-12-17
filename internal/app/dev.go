package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/version"
)

const (
	devStartCommand      = version.Name + " up"
	doctorCheckWorkers   = "queue_workers"
	devRestartNamesKey   = "names"
	devLogNameKey        = "name"
	devRestartTimeout    = toolCallTimeout - 5*time.Second
	devNoLogs            = "No dev logs: nothing runs for this app, or it exited cleanly."
	devUnknownLogMessage = "Refused: no dev log named "
)

type stoppedStack struct {
	Running bool   `json:"running"`
	Root    string `json:"root"`
	Start   string `json:"start"`
}

// queueBacklog is the jobs pending on an app's queue connection, or why no
// job on it waits for a worker.
type queueBacklog struct {
	connection string
	pending    int64
	idle       string
}

type backlogReader func(ctx context.Context) (queueBacklog, error)

var errNoBacklog = errors.New("cannot read the backlog")

func devDir(ctx context.Context, req *mcp.CallToolRequest) (*laravel.Project, string, error) {
	proj, err := resolveProject(ctx, req, liveEnv)
	if err != nil {
		return nil, "", err
	}

	dir, err := runtimeDirOf(ctx, proj)

	return proj, dir, err
}

func runtimeDirOf(ctx context.Context, proj *laravel.Project) (string, error) {
	env, err := toolEnvFromCtx(ctx)
	if err != nil {
		return "", err
	}

	dir, err := rundir.Dir(env.cfg.StateHome, proj.Root())
	if err != nil {
		return "", fmt.Errorf("locate the runtime directory of %s: %w", proj.Root(), err)
	}

	return dir, nil
}

func devStatus(ctx context.Context, req *mcp.CallToolRequest, _ map[string]any) (toolResult, error) {
	proj, dir, err := devDir(ctx, req)
	if err != nil {
		return toolResult{}, err
	}

	return devStatusOf(ctx, dir, proj.Root())
}

func devStatusOf(ctx context.Context, dir, root string) (toolResult, error) {
	status, err := rundir.ReadStatus(dir, root)
	if err != nil {
		return toolResult{}, fmt.Errorf("read the status of %s: %w", root, err)
	}

	if !status.Running {
		return jsonResult(ctx, stoppedStack{Running: false, Root: root, Start: startCommand(root)}), nil
	}

	return jsonResult(ctx, status), nil
}

func startCommand(root string) string {
	return strings.Replace(devStartCommand, " ", " -C "+strconv.Quote(root)+" ", 1)
}

func devRestart(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	proj, dir, err := devDir(ctx, req)
	if err != nil {
		return toolResult{}, err
	}

	return devRestartOf(ctx, dir, proj.Root(), argStrSlice(args, devRestartNamesKey))
}

func devRestartOf(ctx context.Context, dir, root string, names []string) (toolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, devRestartTimeout)
	defer cancel()

	parts, err := rundir.Restart(ctx, dir, names)

	switch {
	case errors.Is(err, rundir.ErrNotRunning):
		return toolErrResult("Nothing runs for " + root + "; start it with `" + startCommand(root) + "`."), nil
	case errors.Is(err, rundir.ErrUnknownPart):
		return toolErrResult("Refused: " + err.Error()), nil
	case err != nil:
		return toolResult{}, fmt.Errorf("restart %s: %w", root, err)
	}

	return jsonResult(ctx, parts), nil
}

func devLog(dir string, args map[string]any) (toolResult, error) {
	names, err := rundir.LogNames(dir)
	if err != nil {
		return toolResult{}, fmt.Errorf("list the logs in %s: %w", dir, err)
	}

	if len(names) == 0 {
		return textResult(devNoLogs), nil
	}

	if name := argString(args, devLogNameKey); name != "" {
		if !slices.Contains(names, name) {
			return toolErrResult(
				devUnknownLogMessage + strconv.Quote(name) + " (have: " + strings.Join(names, ", ") + ").",
			), nil
		}

		names = []string{name}
	}

	limit := argClampInt(args, "limit", logDefaultLimit, logMaxLimit)

	var out []string

	for _, name := range names {
		tail, lines, err := rundir.OpenTail(dir, name, limit)
		if err != nil {
			return toolResult{}, fmt.Errorf("read the %s log: %w", name, err)
		}

		err = tail.Close()
		if err != nil {
			return toolResult{}, fmt.Errorf("close the %s log: %w", name, err)
		}

		for _, line := range lines {
			if len(names) > 1 {
				line = stack.Prefixed(name, line)
			}

			out = append(out, line)
		}
	}

	return textResult(strings.Join(out, "\n")), nil
}

func queueWorkersCheck(ctx context.Context, status rundir.Status, backlog backlogReader) doctorCheck {
	var groups []string

	for _, part := range status.Parts() {
		if stack.IsQueuePart(part.Name) && part.State != rundir.PhaseGaveUp && part.State != rundir.PhaseStopped {
			groups = append(groups, part.Name)
		}
	}

	if len(groups) > 0 {
		return doctorCheck{doctorCheckWorkers, statusOK, "running: " + strings.Join(groups, ", ")}
	}

	read, err := backlog(ctx)
	if err != nil {
		return doctorCheck{doctorCheckWorkers, statusSkip, err.Error()}
	}

	if read.idle != "" {
		return doctorCheck{doctorCheckWorkers, statusOK, "no worker needed: " + read.idle}
	}

	if read.pending == 0 {
		return doctorCheck{doctorCheckWorkers, statusOK, "no jobs pending on " + read.connection}
	}

	return doctorCheck{doctorCheckWorkers, statusWarn, fmt.Sprintf(
		"%d job(s) pending on %s and no worker group runs — run `%s queue` or `%s`",
		read.pending, read.connection, version.Name, devStartCommand)}
}

// queueGroups resolves the configured worker groups on conn.
func queueGroups(cfg devconfig.Queue, conn queue.Connection) ([]queue.Group, error) {
	groups := make([]queue.Group, 0, len(cfg.Groups))

	for _, name := range cfg.GroupNames() {
		group, err := cfg.Group(name)
		if err != nil {
			return nil, fmt.Errorf("read queue group %s: %w", name, err)
		}

		resolved, err := queue.NewGroup(name, group, conn)
		if err != nil {
			return nil, fmt.Errorf("resolve queue group %s: %w", name, err)
		}

		groups = append(groups, resolved)
	}

	return groups, nil
}

func probeBacklog(proj *laravel.Project, cfg devconfig.Queue) backlogReader {
	return func(ctx context.Context) (queueBacklog, error) {
		name := queue.ConnectionName(proj, cfg.Connection)

		resolved, err := queue.Resolve(proj, name)
		if err != nil {
			return queueBacklog{}, fmt.Errorf("resolve the queue connection: %w", err)
		}

		backlog := queueBacklog{connection: name, pending: 0, idle: resolved.Idle()}

		for _, conn := range resolved.Workers() {
			probed, ok := conn.Probed()
			if !ok {
				return queueBacklog{}, fmt.Errorf("%w: %s", errNoBacklog, conn.Route().Note())
			}

			pending, err := pendingOn(ctx, proj, cfg, probed)
			if err != nil {
				return queueBacklog{}, err
			}

			backlog.pending += pending
		}

		return backlog, nil
	}
}

// pendingOn is the jobs pending on the queues of cfg's groups on conn.
func pendingOn(ctx context.Context, proj *laravel.Project, cfg devconfig.Queue, conn queue.Probed) (int64, error) {
	groups, err := queueGroups(cfg, conn.Connection())
	if err != nil {
		return 0, err
	}

	probe, err := queue.NewProbe(ctx, proj, conn)
	if err != nil {
		return 0, fmt.Errorf("open the queue probe: %w", err)
	}

	depths, err := probeDepths(ctx, probe, queue.QueuesOf(groups))

	err = errors.Join(err, probe.Close())
	if err != nil {
		return 0, err
	}

	return queue.TotalsOf(depths).Pending, nil
}
