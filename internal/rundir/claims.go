//go:build unix

package rundir

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
	"github.com/stubbedev/laraveld/version"
)

const (
	claimsDir       = "claims"
	claimLockName   = "lock"
	claimFilePrefix = "claim."
	claimFileSuffix = ".json"
)

var (
	// ErrNoClaims is a Claims value not made by NewClaims, which has
	// nowhere to keep its claims.
	ErrNoClaims = errors.New("claims not made by NewClaims")
	// ErrSettingGone is a setting whose server is no longer the one its
	// claims were made on, as after a restart.
	ErrSettingGone  = errors.New("the server the setting was claimed on is gone")
	errClaimsRoot   = errors.New("the state root of claims is not an absolute path")
	errClaimantGone = errors.New("no live process to claim for")
)

// Setting is one setting of a server that laraveld processes raise while
// they run and restore once the last of them exits. Get and Set fail with an
// error wrapping ErrSettingGone once the server is no longer the one the
// claims were made on.
type Setting interface {
	Get(ctx context.Context) (string, error)
	Set(ctx context.Context, value string) error
}

// Claims are the claims of one laraveld process on the settings it raised,
// kept with those of every other laraveld process of the user: below the
// state root, one directory per server, named by the identity the server
// reports, so every address that reaches it shares its claims, locked while
// a claim is made or released and removed once it holds none, holding one
// file per claiming process with the value the setting had before laraveld
// first raised it.
type Claims struct {
	root  string
	pid   int
	start procstate.StartTime
}

// ReleaseOutcome is what Release did to a setting.
type ReleaseOutcome int

// The outcomes of Release.
const (
	// ReleaseUnclaimed is a setting the process holds no claim on: it is
	// left as it is.
	ReleaseUnclaimed ReleaseOutcome = iota
	// ReleaseShared is a setting another live process still claims: it
	// stays raised for that process.
	ReleaseShared
	// ReleaseRestored is a setting that still held the raised value and was
	// set back to its original.
	ReleaseRestored
	// ReleaseChanged is a setting someone else changed since laraveld
	// raised it: it is left as they set it.
	ReleaseChanged
)

// Release is the outcome of releasing the claim on the setting of one
// server. Original is the value before laraveld raised it and Current the
// value Release found, both set for ReleaseRestored and ReleaseChanged.
type Release struct {
	Server   string
	Outcome  ReleaseOutcome
	Original string
	Current  string
}

type claim struct {
	Original string `json:"original"`
	Raised   string `json:"raised"`
}

// claimFile is a claim as its process keeps it, with when that process
// started, so a later process that reuses the pid is not taken for it. A
// file without a start time counts as the claim of a process that exited.
type claimFile struct {
	claim

	Start *procstate.StartTime `json:"start"`
}

type pidClaim struct {
	pid   int
	live  bool
	claim claim
}

// heldClaims are the claims on one server while its lock is held.
type heldClaims struct {
	claimsLock

	pid    int
	start  procstate.StartTime
	own    *claim
	others []pidClaim
}

// claimsLock is the held lock of one server's claims directory.
type claimsLock struct {
	dir  string
	file *os.File
}

// NewClaims returns the claims of the live process pid, kept below
// stateHome, which must be an absolute path, as StateHome returns.
func NewClaims(stateHome string, pid int) (Claims, error) {
	if !filepath.IsAbs(stateHome) {
		return Claims{}, fmt.Errorf("%w: %q", errClaimsRoot, stateHome)
	}

	start, live, err := procstate.Started(pid)
	if err != nil {
		return Claims{}, fmt.Errorf("look up when the claiming process started: %w", err)
	}

	if !live {
		return Claims{}, fmt.Errorf("%w: pid %d", errClaimantGone, pid)
	}

	return Claims{root: filepath.Join(stateHome, version.Name, claimsDir), pid: pid, start: start}, nil
}

// Raise sets the setting of server, the identity the server reports, to
// raise(current) when that differs from its current value, and claims it
// with the value the server then reports, which may spell it differently: so
// the setting is restored once every process that claims it has released it. When the setting already
// holds a value laraveld raised, the claim keeps that claim's original, even
// when its process died, and claims of dead processes are dropped. A setting
// raise leaves as it is and no laraveld raised is not claimed. Claims not
// made by NewClaims fail with ErrNoClaims.
func (c Claims) Raise(ctx context.Context, server string, setting Setting, raise func(current string) string) error {
	held, err := c.hold(server)
	if err != nil {
		return err
	}

	err = held.raise(ctx, setting, raise)
	if err != nil {
		err = fmt.Errorf("claim the setting of %s: %w", server, err)
	}

	return errors.Join(err, held.unlock())
}

// Release drops the process's claim on the setting of server. When no
// other live process claims it, the setting is set back to its original if
// it still holds the value laraveld raised, and left alone otherwise. A
// claim whose setting could not be read or restored is kept, so the next
// laraveld to claim the setting inherits it, unless the server is gone: then
// it is dropped with the claims of dead processes, as no server will report
// its identity again. Release then removes the directory of every server no
// process claims. Claims not made by NewClaims fail with ErrNoClaims.
func (c Claims) Release(ctx context.Context, server string, setting Setting) (Release, error) {
	held, err := c.hold(server)
	if err != nil {
		return Release{Server: server, Outcome: ReleaseUnclaimed, Original: "", Current: ""}, err
	}

	rel, err := held.release(ctx, setting)
	rel.Server = server

	if err != nil {
		err = fmt.Errorf("release the setting of %s: %w", server, err)
	}

	return rel, errors.Join(err, held.unlock(), c.removeUnclaimed())
}

// removeUnclaimed removes the directory of every server no process claims:
// those whose claims were released while their server went by another
// identity, as after a restart or in a laraveld that named servers by
// address.
func (c Claims) removeUnclaimed() error {
	entries, err := os.ReadDir(c.root)
	if err != nil {
		return fmt.Errorf("read the claims root %s: %w", c.root, err)
	}

	errs := make([]error, 0, len(entries))

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		lock, err := lockClaims(filepath.Join(c.root, entry.Name()))
		if err != nil {
			errs = append(errs, err)

			continue
		}

		errs = append(errs, lock.unlock())
	}

	return errors.Join(errs...)
}

func (h *heldClaims) raise(ctx context.Context, setting Setting, raise func(string) string) error {
	current, err := setting.Get(ctx)
	if err != nil {
		return err //nolint:wrapcheck // Raise names the server
	}

	original, inherited := h.originalOf(current)

	raised := raise(current)
	if raised != current {
		raised, err = settle(ctx, setting, raised)
		if err != nil {
			return err
		}
	}

	if raised == current && !inherited {
		return errors.Join(h.removeOwn(), h.removeDead())
	}

	return errors.Join(h.record(claim{Original: original, Raised: raised}), h.removeDead())
}

func (h *heldClaims) release(ctx context.Context, setting Setting) (Release, error) {
	rel := Release{Server: "", Outcome: ReleaseUnclaimed, Original: "", Current: ""}

	if h.own == nil {
		return rel, nil
	}

	if h.othersLive() {
		rel.Outcome = ReleaseShared

		return rel, h.removeOwn()
	}

	rel, err := h.restore(ctx, setting, rel)
	if err != nil && !errors.Is(err, ErrSettingGone) {
		return rel, err
	}

	return rel, errors.Join(err, h.removeOwn(), h.removeDead())
}

func (h *heldClaims) restore(ctx context.Context, setting Setting, rel Release) (Release, error) {
	current, err := setting.Get(ctx)
	if err != nil {
		return rel, err //nolint:wrapcheck // Release names the server
	}

	rel.Original, rel.Current, rel.Outcome = h.own.Original, current, ReleaseChanged

	if current == h.own.Raised {
		err = setting.Set(ctx, h.own.Original)
		if err != nil {
			return rel, err //nolint:wrapcheck // Release names the server
		}

		rel.Outcome = ReleaseRestored
	}

	return rel, nil
}

func settle(ctx context.Context, setting Setting, value string) (string, error) {
	err := setting.Set(ctx, value)
	if err != nil {
		return "", err //nolint:wrapcheck // the caller names the server
	}

	return setting.Get(ctx) //nolint:wrapcheck // the caller names the server
}

func (c Claims) hold(server string) (*heldClaims, error) {
	if c.root == "" {
		return nil, ErrNoClaims
	}

	lock, err := lockClaims(filepath.Join(c.root, escapeName(server)))
	if err != nil {
		return nil, err
	}

	held := &heldClaims{claimsLock: lock, pid: c.pid, start: c.start, own: nil, others: nil}

	err = held.read()
	if err != nil {
		return nil, errors.Join(err, held.unlock())
	}

	return held, nil
}

// lockClaims locks the claims directory dir, creating it when it is
// missing. A lock file that unlock removed while this process waited on it
// is no longer the directory's lock, so it locks anew.
func lockClaims(dir string) (claimsLock, error) {
	path := filepath.Join(dir, claimLockName)

	for {
		err := os.MkdirAll(dir, dirMode)
		if err != nil {
			return claimsLock{}, fmt.Errorf("create the claims directory %s: %w", dir, err)
		}

		file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, fileMode) //nolint:gosec // G304: our own runtime file
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return claimsLock{}, fmt.Errorf("open %s: %w", path, err)
		}

		current, err := lockedAt(file, path)
		if err != nil {
			return claimsLock{}, errors.Join(err, file.Close())
		}

		if current {
			return claimsLock{dir: dir, file: file}, nil
		}

		err = file.Close()
		if err != nil {
			return claimsLock{}, fmt.Errorf("close %s: %w", path, err)
		}
	}
}

// lockedAt locks file and reports whether it is still the file at path.
func lockedAt(file *os.File, path string) (bool, error) {
	var err error

	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}

	if err != nil {
		return false, fmt.Errorf("lock %s: %w", path, err)
	}

	return stillAt(file, path)
}

func (h *heldClaims) read() error {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return fmt.Errorf("read the claims directory %s: %w", h.dir, err)
	}

	for _, entry := range entries {
		pid, isClaim := pidOfFileName(entry.Name(), claimFilePrefix, claimFileSuffix)
		if !isClaim {
			continue
		}

		found, err := readClaim(h.path(pid))
		if err != nil {
			return err
		}

		if pid == h.pid && found.startedAt(h.start) {
			h.own = &found.claim

			continue
		}

		live, err := found.live(pid)
		if err != nil {
			return fmt.Errorf("check the claim of pid %d in %s: %w", pid, h.dir, err)
		}

		h.others = append(h.others, pidClaim{pid: pid, live: live, claim: found.claim})
	}

	slices.SortFunc(h.others, func(a, b pidClaim) int { return cmp.Compare(a.pid, b.pid) })

	return nil
}

func (f claimFile) startedAt(start procstate.StartTime) bool {
	return f.Start != nil && *f.Start == start
}

func (f claimFile) live(pid int) (bool, error) {
	if f.Start == nil {
		return false, nil
	}

	start, live, err := procstate.Started(pid)

	return live && start == *f.Start, err //nolint:wrapcheck // the caller names the claim
}

func readClaim(path string) (claimFile, error) {
	var found claimFile

	raw, err := os.ReadFile(path) //nolint:gosec // G304: our own runtime file
	if err != nil {
		return found, fmt.Errorf("read %s: %w", path, err)
	}

	err = json.Unmarshal(raw, &found)
	if err != nil {
		return found, fmt.Errorf("parse %s: %w", path, err)
	}

	return found, nil
}

func (h *heldClaims) path(pid int) string {
	return filepath.Join(h.dir, pidFileName(claimFilePrefix, pid, claimFileSuffix))
}

func (h *heldClaims) originalOf(current string) (string, bool) {
	if h.own != nil && h.own.Raised == current {
		return h.own.Original, true
	}

	for _, other := range h.others {
		if other.claim.Raised == current {
			return other.claim.Original, true
		}
	}

	return current, false
}

func (h *heldClaims) othersLive() bool {
	return slices.ContainsFunc(h.others, func(other pidClaim) bool { return other.live })
}

func (h *heldClaims) record(own claim) error {
	return writeJSONAtomic(h.path(h.pid), claimFile{claim: own, Start: &h.start})
}

func (h *heldClaims) removeOwn() error {
	return removeFile(h.path(h.pid))
}

func (h *heldClaims) removeDead() error {
	errs := make([]error, 0, len(h.others))

	for _, other := range h.others {
		if !other.live && other.pid != h.pid {
			errs = append(errs, removeFile(h.path(other.pid)))
		}
	}

	return errors.Join(errs...)
}

// unlock removes the directory when it holds no claim, then lets the next
// process in.
func (l claimsLock) unlock() error {
	err := l.removeUnclaimed()

	closeErr := l.file.Close()
	if closeErr != nil {
		closeErr = fmt.Errorf("unlock %s: %w", l.file.Name(), closeErr)
	}

	return errors.Join(err, closeErr)
}

func (l claimsLock) removeUnclaimed() error {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return fmt.Errorf("read the claims directory %s: %w", l.dir, err)
	}

	if slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return entry.Name() != claimLockName }) {
		return nil
	}

	return errors.Join(removeFile(l.file.Name()), removeEmptyDir(l.dir))
}
