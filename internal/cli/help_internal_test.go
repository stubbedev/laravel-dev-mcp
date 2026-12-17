package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/version"
)

func TestCheckedInReferenceMatchesCommands(t *testing.T) {
	t.Parallel()

	got := runFake(t, helpName, "--"+markdownFlag)
	if got.exit != exitOK {
		t.Fatalf("exit = %d, stderr = %s", got.exit, got.stderr)
	}

	checkedIn, err := os.ReadFile(filepath.Join("..", "..", referenceFile))
	if err != nil {
		t.Fatal(err)
	}

	if got.stdout != string(checkedIn) {
		t.Errorf("%s is out of date with the command tree; run `just sync-docs`", referenceFile)
	}
}

func TestReferenceCoversEveryCommandAndSetting(t *testing.T) {
	t.Parallel()

	got := runFake(t, helpName, "--"+markdownFlag)

	for _, cmd := range documented(newRootCmd(newEnv(testHost(t, false, nil, new(fakeServer).serve)))) {
		if !strings.Contains(got.stdout, "\n## "+cmd.CommandPath()+"\n") {
			t.Errorf("no section for %s", cmd.CommandPath())
		}
	}

	for _, want := range []string{"| `serve.on_change` |", "| `queue.groups.<name>.poll` |", "--" + markdownFlag} {
		if !strings.Contains(got.stdout, want) {
			t.Errorf("reference lacks %q", want)
		}
	}

	if !strings.Contains(got.stdout, "## "+devconfig.FileName+"\n") {
		t.Errorf("no section for %s", devconfig.FileName)
	}
}

func TestReferenceShowsASettingsBounds(t *testing.T) {
	t.Parallel()

	got := runFake(t, helpName, "--"+markdownFlag)
	want := "| `processes.<name>.port` | integer, at least 1, at most " + strconv.Itoa(devconfig.MaxPort) + " |"

	if !strings.Contains(got.stdout, want) {
		t.Errorf("reference lacks %q", want)
	}
}

func TestReferenceRendersTheExitCodeTable(t *testing.T) {
	t.Parallel()

	got := runFake(t, helpName, "--"+markdownFlag)

	_, section, found := strings.Cut(got.stdout, "\n## "+exitHeading+"\n")
	if !found {
		t.Fatalf("no section for %s", exitHeading)
	}

	section, _, _ = strings.Cut(section, "\n## ")

	var rows []string

	for line := range strings.Lines(section) {
		if strings.HasPrefix(line, "| ") && !strings.HasPrefix(line, "| Exit ") {
			rows = append(rows, line)
		}
	}

	codes := exitCodes()
	if len(rows) != len(codes) {
		t.Fatalf("%d rows, want %d:\n%s", len(rows), len(codes), section)
	}

	for row, code := range codes {
		prefix := "| " + strconv.Itoa(code.exit) + " | "
		if code.code != "" {
			prefix += "`" + code.code + "` | "
		}

		if !strings.HasPrefix(rows[row], prefix) {
			t.Errorf("row %d = %q, want prefix %q", row, rows[row], prefix)
		}
	}
}

func TestHelpShowsTheNamedCommand(t *testing.T) {
	t.Parallel()

	got := runFake(t, helpName, serveName)
	if got.exit != exitOK || !strings.Contains(got.stdout, "Usage:\n  "+version.Name+" "+serveName) {
		t.Fatalf("exit = %d, stdout = %s, stderr = %s", got.exit, got.stdout, got.stderr)
	}

	if !strings.Contains(got.stdout, "-h, --help") {
		t.Errorf("help of %s lacks its --help flag:\n%s", serveName, got.stdout)
	}
}

func TestHelpUsageErrors(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{helpName, "srve"}, {helpName, "--" + markdownFlag, serveName}} {
		if got := runFake(t, args...); got.exit != exitUsage {
			t.Errorf("%v: exit = %d, want %d; stderr = %s", args, got.exit, exitUsage, got.stderr)
		}
	}

	got := runFake(t, helpName, "srve")
	if !strings.Contains(got.stderr, "Did you mean this? "+serveName) {
		t.Errorf("no suggestion for a misspelt command: %s", got.stderr)
	}
}

func TestHelpCommandPassesHelpLint(t *testing.T) {
	t.Parallel()

	cmd := newHelpCmd(newEnv(testHost(t, false, nil, new(fakeServer).serve)))

	if cmd.Short == "" || len(cmd.Short) > maxShortLength || cmd.Example == "" || cmd.Args == nil {
		t.Errorf("%s: Short %q, Example %q, Args set %t", helpName, cmd.Short, cmd.Example, cmd.Args != nil)
	}

	if flag := cmd.Flags().Lookup(markdownFlag); flag == nil || flag.Usage == "" {
		t.Errorf("--%s has no usage text", markdownFlag)
	}
}
