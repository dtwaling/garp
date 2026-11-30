//go:build linux

package boundedrun

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const provenanceOpenFlags = syscall.O_NONBLOCK

var scopeSequence atomic.Uint64

type platformRunner struct {
	unit, dir string
	stdin     *os.File
	exited    <-chan error
	// launcher is the owned systemd-run process, retained after Start so a
	// failed initialization can still terminate and reap it. exited remains
	// the single wait result; terminateLauncher joins it instead of re-waiting.
	launcher *exec.Cmd
	// Launcher stderr capture, retained for setup diagnostics. diagPipe is the
	// owned read endpoint; endDiagnostics joins diagDone before diagBuf fields
	// are read (limitedBuffer single-writer contract).
	diagPipe            *os.File
	diagDone            <-chan error
	diagBuf             *limitedBuffer
	launcherExit        error
	launcherStderr      string
	launcherStderrTrunc bool
}

func (b *platformRunner) unitName() string { return b.unit }
func parseUnifiedCgroupPath(data []byte) (string, error) {
	var found string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "0::") {
			continue
		}
		path := strings.TrimPrefix(line, "0::")
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || found != "" {
			return "", fmt.Errorf("invalid unified cgroup path %q", path)
		}
		found = path
	}
	if found == "" {
		return "", errors.New("missing unified 0:: cgroup entry")
	}
	return found, nil
}
func separatedScope(caller, scope string) bool {
	contains := func(parent, child string) bool {
		return parent == "/" || parent == child || strings.HasPrefix(child, parent+"/")
	}
	return !contains(caller, scope) && !contains(scope, caller) && !strings.Contains(scope+"/", "/hermes-gateway.service/")
}

// initCgroupNS identifies the initial cgroup namespace by the fixed nsfs
// inode every mainline kernel assigns it; container tooling relies on the
// same stable initial-namespace identities. Any other identity means the
// process roots its unified hierarchy view at an interior cgroup.
const initCgroupNS = "cgroup:[4026531835]"

// The root-view verification reads these paths; they are variables only so
// tests can point the checks at fixture state, mirroring cgroupFSRoot.
var (
	mountInfoPath    = "/proc/self/mountinfo"
	selfCgroupNSPath = "/proc/self/ns/cgroup"
)

// mountEntry is one parsed mountinfo line, retaining only the fields the
// completeness proof needs.
type mountEntry struct {
	id, parent               int
	root, mountPoint, fstype string
}

// topmostAt identifies the actually accessible mount among the mounts stacked
// at one mountpoint. Mounting over a mountpoint parents the new mount to the
// previous topmost there (proc_pid_mountinfo(5)), so the mounts stacked at one
// mountpoint form a chain and its top -- the mount path resolution actually
// reaches at that path -- is the one no sibling lists as its parent. Numeric
// mount IDs are never consulted for ordering: the kernel allocates them from
// a reusable pool and frees them on unmount, so their numeric order carries
// no information. A mount whose parent ID equals its own ID is not a stacked
// edge: proc_pid_mountinfo(5) field (2) permits that self-relation for the
// root of the mount namespace's mount tree, and the namespace root does not
// overmount itself, so a self-parent edge never excludes a mount from being
// topmost. A stack that does not resolve to exactly one topmost mount
// cannot be classified and is reported as unresolvable.
func topmostAt(stacked []*mountEntry) (*mountEntry, bool) {
	if len(stacked) == 0 {
		return nil, false
	}
	below := make(map[int]bool, len(stacked))
	for _, m := range stacked {
		if m.parent != m.id {
			below[m.parent] = true
		}
	}
	var top []*mountEntry
	for _, m := range stacked {
		if !below[m.id] {
			top = append(top, m)
		}
	}
	if len(top) != 1 {
		return nil, false
	}
	return top[0], true
}

// checkUnifiedRootView proves from kernel mount and namespace state that
// /sys/fs/cgroup presents the complete unified hierarchy from its real
// global root, and that every policy read under it resolves on that cgroup2
// hierarchy. A visible "/" is never assumed to be the unrestricted global
// root: a cgroup namespace roots its cgroup2 mount at an interior cgroup, so
// every ancestor above it -- including any enforcing memory policy -- is
// hidden while the mount still reports root "/", and a bind mount can
// present an arbitrary subtree the same way. Only the initial cgroup
// namespace roots cgroup2 mounts at the true global root, so any other
// namespace identity fails closed.
//
// Mount topology is established from parent relations in mountinfo, never
// from numeric mount IDs, which the kernel reuses after unmount
// (proc_pid_mountinfo(5)). The effective mount is the top of the stack at
// /sys/fs/cgroup, so a stacked truncated-root mount cannot borrow
// completeness from a complete mount hidden below it. Every mount listed at
// an ancestor path (/, /sys, /sys/fs) is checked against the effective
// mount's actual parent chain: a topmost ancestor mount outside that chain
// redirects path resolution into its own filesystem, covering the unified
// mount entirely, so it is refused. The parent chain may legitimately end
// at an unlisted parent ID -- the namespace root mount can parent outside
// the snapshot after unshare or pivot_root, and mountinfo is the kernel's
// complete enumeration of the namespace, so no unlisted mount exists to
// cover anything -- while every listed ancestor-path mount is still
// verified. The chain may likewise end at a self-parented mount at /, the
// namespace-root sentinel proc_pid_mountinfo(5) field (2) permits for the
// root of the mount namespace's mount tree: it is not a stacked edge, while
// a self-parented mount at any other path is refused. Chain mounts that do
// not live on the unified path, cyclic
// parent relations, and unparseable or duplicate-ID entries are refused
// rather than classified.
//
// Mount state that replaces the effective cgroup2 mount at /sys/fs/cgroup,
// or mounts anything under it that could divert a policy read -- a cgroup2
// submount, a mount of any other filesystem, or a bind from a cgroup v1
// hierarchy, including single-file binds over control files themselves --
// fails closed. Only legacy v1 hierarchy mounts under the unified mount are
// admitted alongside it: an fstype cgroup mount rooted at its own hierarchy
// root is necessarily a directory subtree exposing no cgroup2 control
// files, so policy reads reaching into one fail closed as missing
// controls, and binds always report a root other than "/" and are refused
// instead. A presentation that cannot be proven complete never reaches
// policy accounting: no set of readable-looking control files can rule out
// hidden enforcing ancestors above a truncated root.
func checkUnifiedRootView() error {
	target, err := os.Readlink(selfCgroupNSPath)
	if err != nil {
		return fmt.Errorf("%w: cgroup namespace identity: %v", ErrUnavailable, err)
	}
	if target != initCgroupNS {
		return fmt.Errorf("%w: cgroup namespace %s is not the initial namespace; the hierarchy above the visible root is hidden", ErrUnavailable, target)
	}
	data, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return fmt.Errorf("%w: mount state: %v", ErrUnavailable, err)
	}
	const unifiedMount = "/sys/fs/cgroup"
	// Strict ancestor paths of the unified mount: a mount at any of them can
	// cover the unified mount, redirecting every policy read under it into
	// its own filesystem.
	var prefixes []string
	for p := filepath.Dir(unifiedMount); ; p = filepath.Dir(p) {
		prefixes = append(prefixes, p)
		if p == "/" {
			break
		}
	}
	byID := make(map[int]*mountEntry)
	at := make(map[string][]*mountEntry)
	var diverting string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		sep := -1
		for i, field := range fields {
			if field == "-" {
				sep = i
				break
			}
		}
		if sep < 6 || sep+1 >= len(fields) {
			return fmt.Errorf("%w: unparseable mount entry %q", ErrUnavailable, line)
		}
		id, idErr := strconv.Atoi(fields[0])
		parent, parentErr := strconv.Atoi(fields[1])
		if idErr != nil || parentErr != nil || id < 0 || parent < 0 {
			return fmt.Errorf("%w: unparseable mount ID in %q", ErrUnavailable, line)
		}
		root, mountPoint, fstype := fields[3], fields[4], fields[sep+1]
		if _, dup := byID[id]; dup {
			// Mount IDs are unique within one snapshot; reuse happens only
			// after unmount. A duplicate entry cannot be classified.
			return fmt.Errorf("%w: duplicate mount ID %d in %q", ErrUnavailable, id, line)
		}
		entry := &mountEntry{id: id, parent: parent, root: root, mountPoint: mountPoint, fstype: fstype}
		byID[id] = entry
		at[mountPoint] = append(at[mountPoint], entry)
		switch {
		case mountPoint == unifiedMount || slices.Contains(prefixes, mountPoint):
			// Classified by the topology proof below, never skipped.
		case !strings.HasPrefix(mountPoint, unifiedMount+"/"):
			// A mount elsewhere cannot divert a policy read under the
			// unified mount.
		case fstype == "cgroup" && root == "/":
			// The one admitted submount class: a legacy v1 hierarchy mount,
			// always a directory subtree exposing no cgroup2 control files,
			// so policy reads reaching into it fail closed as missing
			// controls.
		default:
			// Anything else mounted under the unified mount can divert a
			// policy read off the complete cgroup2 hierarchy, whatever it
			// covers: a single-file bind over a control file answers reads
			// from a foreign filesystem, and a directory bind fabricates an
			// entire ancestor. Binds from a cgroup v1 hierarchy report a
			// root other than "/" and land here too.
			if diverting == "" {
				diverting = fmt.Sprintf("%s (fstype %s)", mountPoint, fstype)
			}
		}
	}
	// The effective mount is the one path resolution actually reaches at the
	// unified path: the top of the stack there, established by parent
	// relations, never by numeric ID order.
	effective, ok := topmostAt(at[unifiedMount])
	if !ok {
		if len(at[unifiedMount]) == 0 {
			return fmt.Errorf("%w: no mount presents the unified hierarchy at %s", ErrUnavailable, unifiedMount)
		}
		return fmt.Errorf("%w: mount stack at %s has no single topmost mount", ErrUnavailable, unifiedMount)
	}
	if effective.fstype != "cgroup2" {
		return fmt.Errorf("%w: effective mount at %s is %q, not cgroup2", ErrUnavailable, unifiedMount, effective.fstype)
	}
	if effective.root != "/" {
		return fmt.Errorf("%w: cgroup2 mount at %s roots at %q, not the complete hierarchy", ErrUnavailable, unifiedMount, effective.root)
	}
	if diverting != "" {
		return fmt.Errorf("%w: mount %s under %s can divert policy reads off the unified hierarchy", ErrUnavailable, diverting, unifiedMount)
	}
	// The parent chain from the effective mount upward is the set of mounts
	// its namespace path actually traverses. Every chain mount must live on
	// that path; one parenting the unified mount from elsewhere would make
	// the stated mountpoints inconsistent, and a cycle cannot exist in real
	// mount state. The chain may end at an unlisted parent, which is not a
	// covering risk: mountinfo enumerates the whole namespace, and every
	// listed ancestor-path mount is verified below. It may equally end at a
	// self-parented mount at /, the namespace-root sentinel rather than a
	// stacked edge; the check below refuses a self-parented mount at any
	// other path.
	chain := map[int]bool{effective.id: true}
	cur := effective
	for cur.parent != cur.id {
		parent, ok := byID[cur.parent]
		if !ok {
			break
		}
		if chain[parent.id] {
			return fmt.Errorf("%w: cyclic parent relation between mounts %d and %d", ErrUnavailable, cur.id, parent.id)
		}
		if parent.mountPoint != unifiedMount && !slices.Contains(prefixes, parent.mountPoint) {
			return fmt.Errorf("%w: mount %d at %s parents the unified mount from outside its path", ErrUnavailable, parent.id, parent.mountPoint)
		}
		chain[parent.id] = true
		cur = parent
	}
	if cur.parent == cur.id && cur.mountPoint != "/" {
		return fmt.Errorf("%w: self-parented mount %d sits at %q, not the namespace root", ErrUnavailable, cur.id, cur.mountPoint)
	}
	// A topmost mount at an ancestor path redirects path resolution into its
	// own filesystem before the chain can be traversed, covering the
	// unified mount entirely. Only a topmost mount on the chain preserves
	// the path to the effective cgroup2 mount.
	for _, prefix := range prefixes {
		if len(at[prefix]) == 0 {
			continue
		}
		top, ok := topmostAt(at[prefix])
		if !ok {
			return fmt.Errorf("%w: mount stack at %s has no single topmost mount", ErrUnavailable, prefix)
		}
		if !chain[top.id] {
			return fmt.Errorf("%w: mount at %s covers %s, so policy reads cannot reach the effective cgroup2 mount", ErrUnavailable, prefix, unifiedMount)
		}
	}
	return nil
}

// checkSharedMemoryPolicy rejects shared group-OOM domains with a finite limit
// at or above them: the scope's concurrency budget plus holder allowance cannot reserve
// headroom against concurrent sibling usage. Every common ancestor participates,
// including the visible root: its policy files are accounted like any other
// shared ancestor, and absent memory-controller files at the root prove
// nothing unless verifiedGlobalRoot reports that checkUnifiedRootView proved
// this root is the real global hierarchy root -- the native common path where
// the real root exposes no memory-controller limit files. On unverified paths,
// missing, unreadable or malformed controls fail closed, because hidden
// ancestors above a truncated or namespaced root cannot be ruled out.
func checkSharedMemoryPolicy(root, caller, scope string, verifiedGlobalRoot bool) error {
	for _, path := range []string{caller, scope} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("%w: invalid cgroup path %q", ErrUnavailable, path)
		}
	}
	if !separatedScope(caller, scope) {
		return fmt.Errorf("%w: refusing scope kill-domain overlap: caller=%s scope=%s", ErrUnavailable, caller, scope)
	}
	var sharedGroup string
	for ancestor := filepath.Dir(scope); ; ancestor = filepath.Dir(ancestor) {
		if ancestor == "/" || caller == ancestor || strings.HasPrefix(caller, ancestor+"/") {
			policy := make(map[string]string, 2)
			for _, name := range []string{"memory.max", "memory.oom.group"} {
				data, err := os.ReadFile(filepath.Join(root, ancestor, name))
				if err != nil {
					if ancestor == "/" && errors.Is(err, os.ErrNotExist) {
						if !verifiedGlobalRoot {
							return fmt.Errorf("%w: visible root has no readable %s: an unverified hierarchy presentation cannot rule out hidden enforcing ancestors", ErrUnavailable, name)
						}
						// The native common path: a verified global root
						// without memory-controller limit files is the
						// absence of root enforcement, not an unknown policy.
						continue
					}
					return fmt.Errorf("%w: shared ancestor %s: %v", ErrUnavailable, ancestor, err)
				}
				policy[name] = strings.TrimSpace(string(data))
			}
			limit, limitPresent := policy["memory.max"]
			if !limitPresent {
				limit = "max"
			}
			group, groupPresent := policy["memory.oom.group"]
			if !groupPresent {
				group = "0"
			}
			if limit != "max" {
				if _, err := strconv.ParseUint(limit, 10, 64); err != nil || strings.HasPrefix(limit, "+") {
					return fmt.Errorf("%w: shared ancestor %s: malformed memory.max %q", ErrUnavailable, ancestor, limit)
				}
			}
			if group != "0" && group != "1" {
				return fmt.Errorf("%w: shared ancestor %s: malformed memory.oom.group %q", ErrUnavailable, ancestor, group)
			}
			// An OOM at an enforcing ancestor can select a group-enabled
			// descendant even when that descendant's own memory.max is unlimited.
			if group == "1" {
				sharedGroup = ancestor
			}
			if limit != "max" && sharedGroup != "" {
				return fmt.Errorf("%w: shared ancestor %s has finite memory.max=%s at or above memory.oom.group=1 domain %s", ErrUnavailable, ancestor, limit, sharedGroup)
			}
		}
		if ancestor == "/" {
			break
		}
	}
	return nil
}

func checkActualMemoryPolicy(scope string) error {
	if err := checkUnifiedRootView(); err != nil {
		return err
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	caller, err := parseUnifiedCgroupPath(data)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return checkSharedMemoryPolicy("/sys/fs/cgroup", caller, scope, true)
}

// The holder uses only shell builtins, retains stdin until EOF, and kills its
// own scope on parent death. Its actual kernel path, never CgroupRoot, drives
// cleanup even when a diagnostic root intentionally prevents initialization.
const watchdog = `root=
while IFS=: read -r hierarchy controllers path; do
 if [ "$hierarchy" = 0 ]; then root=/sys/fs/cgroup$path; fi
done < /proc/self/cgroup
[ -n "$root" ] || exit 1
printf '%s\n' "$$" "$root"
while IFS= read -r ignored; do :; done
printf 1 > "$root/cgroup.kill"
`

func newPlatform(cfg Config) (b *platformRunner, err error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	caller, err := parseUnifiedCgroupPath(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	// Refuse an unprovable hierarchy presentation before any launcher process
	// or unit exists: a truncated root view would otherwise spawn a delegated
	// scope only to be refused -- and torn down -- once holder identity
	// arrives.
	if err := checkUnifiedRootView(); err != nil {
		return nil, err
	}
	b = &platformRunner{unit: fmt.Sprintf("garp-boundedrun-%d-%d.scope", os.Getpid(), scopeSequence.Add(1))}
	input, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	b.stdin = w
	output, ow, err := os.Pipe()
	if err != nil {
		input.Close()
		w.Close()
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	diag, dw, err := os.Pipe()
	if err != nil {
		input.Close()
		w.Close()
		output.Close()
		ow.Close()
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	args := []string{"--user", "--scope", "--quiet", "--collect", "--unit=" + b.unit, "-p", "Delegate=yes", "-p", "OOMPolicy=continue", "-p", "MemoryAccounting=yes", "-p", "TasksAccounting=yes", "-p", "CPUAccounting=yes", "-p", fmt.Sprintf("MemoryMax=%d", int64(cfg.Concurrency)*cfg.Profile.MemoryBytes+(32<<20)), "-p", "MemorySwapMax=0", "-p", fmt.Sprintf("TasksMax=%d", cfg.Concurrency*cfg.Profile.MaxTasks+16), "--", "/bin/sh", "-c", watchdog}
	cmd := exec.Command(cfg.SystemdRun, args...)
	// Keep the EOF watchdog alive when the runner's process group is killed.
	// The launcher remains owned and reaped through b.exited as before.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = input
	cmd.Stdout = ow
	// Retain a capped stderr prefix so setup failures report the launcher's
	// actual cause (for example a refused user-bus connection) instead of only
	// the missing holder identity. Capture is capped by the resolved profile
	// stderr limit and never triggers termination.
	cmd.Stderr = dw
	if err = cmd.Start(); err != nil {
		input.Close()
		w.Close()
		output.Close()
		ow.Close()
		diag.Close()
		dw.Close()
		return nil, fmt.Errorf("%w: start delegated scope: %v", ErrUnavailable, err)
	}
	// Retain the owned launcher so cleanup can terminate and reap it even when
	// it never delivers holder identity; only b.exited ever calls Wait on it.
	b.launcher = cmd
	input.Close()
	ow.Close()
	dw.Close()
	exited := make(chan error, 1)
	b.exited = exited
	go func() { exited <- cmd.Wait(); close(exited) }()
	// The drainer writes exactly one stream into the capped buffer; its fields
	// are read only after diagDone joins (limitedBuffer contract). endDiagnostics
	// owns diag and closes it to unblock the drainer on every failure path.
	// Capture the buffer through a local: the failure path below clears b.
	diagDone := make(chan error, 1)
	diagBuf := &limitedBuffer{capBytes: cfg.Profile.StderrBytes}
	b.diagPipe, b.diagDone, b.diagBuf = diag, diagDone, diagBuf
	go func() { _, e := io.Copy(diagBuf, diag); diagDone <- e }()
	defer output.Close()
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %v", ErrUnavailable, errors.Join(err, b.close(cfg.Grace), b.launcherDiagnostics()))
			b = nil
		}
	}()
	type identity struct {
		pid  int
		path string
		err  error
	}
	ready := make(chan identity, 1)
	go func() {
		s := bufio.NewScanner(output)
		id := identity{}
		if !s.Scan() {
			id.err = errors.New("holder did not report PID")
		} else {
			id.pid, id.err = strconv.Atoi(s.Text())
		}
		if s.Scan() {
			id.path = s.Text()
		} else {
			id.err = errors.Join(id.err, errors.New("holder did not report cgroup"))
		}
		ready <- id
	}()
	select {
	case id := <-ready:
		if id.err != nil {
			return b, id.err
		}
		scope := strings.TrimPrefix(id.path, "/sys/fs/cgroup")
		if !strings.HasPrefix(id.path, "/sys/fs/cgroup/") || !separatedScope(caller, scope) {
			return b, fmt.Errorf("refusing scope kill-domain overlap: caller=%s scope=%s", caller, scope)
		}
		// Use the actual path for cleanup checks, even if the test root is invalid.
		b.dir = id.path
		if err = checkActualMemoryPolicy(scope); err != nil {
			return b, err
		}
		root := filepath.Join(cfg.CgroupRoot, scope)
		if err = os.Mkdir(filepath.Join(root, "holder"), 0755); err != nil {
			return b, err
		}
		if err = writeControl(root, "holder/cgroup.procs", strconv.Itoa(id.pid)); err != nil {
			return b, err
		}
		if err = writeControl(root, "cgroup.subtree_control", "+cpu +memory +pids"); err != nil {
			return b, err
		}
		if err = b.probe(cfg, root); err != nil {
			return b, err
		}
	case <-time.After(cfg.Grace):
		return b, errors.New("timed out discovering delegated holder")
	}
	return b, nil
}

// writeControl never creates a missing control file. Missing capabilities must
// be refusals, not ordinary files that look like successful kernel enforcement.
func writeControl(dir, name, value string) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	return errors.Join(err, f.Close())
}
func configureLeaf(dir string, p Profile) error {
	for _, pair := range [][2]string{{"memory.swap.max", "0"}, {"memory.oom.group", "1"}, {"memory.max", strconv.FormatInt(p.MemoryBytes, 10)}, {"pids.max", strconv.Itoa(p.MaxTasks)}, {"cpu.max", fmt.Sprintf("%d 100000", int64(p.CPUs*100000))}} {
		if err := writeControl(dir, pair[0], pair[1]); err != nil {
			return err
		}
	}
	return nil
}
func startInLeaf(cmd *exec.Cmd, leaf string) error {
	fd, err := syscall.Open(leaf, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: fd, Setpgid: true}
	return cmd.Start()
}
func checkCapabilities(leaf string) error {
	for _, name := range []string{"cgroup.procs", "cgroup.events", "cgroup.kill", "memory.max", "memory.swap.max", "memory.oom.group", "memory.peak", "memory.events", "pids.max", "pids.peak", "pids.events", "cpu.max", "cpu.stat"} {
		if _, err := os.Stat(filepath.Join(leaf, name)); err != nil {
			return err
		}
	}
	return nil
}
func (b *platformRunner) probe(cfg Config, root string) error {
	leaf := filepath.Join(root, "probe-init")
	if err := os.Mkdir(leaf, 0755); err != nil {
		return err
	}
	defer os.Remove(leaf)
	if err := checkCapabilities(leaf); err != nil {
		return err
	}
	// Probe capacity is independent of the target's intentionally tiny limits.
	p := DefaultProfile()
	p.MemoryBytes = 16 << 20
	p.MaxTasks = 6
	if err := configureLeaf(leaf, p); err != nil {
		return err
	}
	cmd := exec.Command("/bin/sleep", "30")
	if err := startInLeaf(cmd, leaf); err != nil {
		return fmt.Errorf("CLONE_INTO_CGROUP self-test: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if err := writeControl(leaf, "cgroup.kill", "1"); err != nil {
		return err
	}
	select {
	case err := <-done:
		if err == nil {
			return errors.New("kill self-test unexpectedly exited normally")
		}
	case <-time.After(cfg.Grace):
		return errors.New("kill self-test did not exit")
	}
	if err := waitEmpty(leaf, cfg.Grace); err != nil {
		return err
	}
	return os.Remove(leaf)
}
func waitScopeGone(dir, unit string, grace time.Duration) error {
	deadline := time.Now().Add(grace)
	for {
		_, err := os.Stat(dir)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("scope %s persists at %s; run systemctl --user stop %s", unit, dir, unit)
		}
		time.Sleep(min(5*time.Millisecond, time.Until(deadline)))
	}
}
func (b *platformRunner) close(grace time.Duration) error {
	start := time.Now()
	err := b.stdin.Close()
	select {
	case waitErr, _ := <-b.exited:
		// Retain the actual launcher exit error for setup diagnostics. A
		// successful close may still report the holder's expected exit status
		// (the watchdog kills its own scope), so this is evidence, not failure.
		b.launcherExit = waitErr
	case <-time.After(grace):
		err = errors.Join(err, fmt.Errorf("holder did not exit; run systemctl --user stop %s", b.unit))
	}
	err = errors.Join(err, b.endDiagnostics(grace, time.Since(start)))
	if b.dir != "" {
		err = errors.Join(err, waitScopeGone(b.dir, b.unit, max(time.Duration(0), grace-time.Since(start))))
	} else {
		// Initialization failed before holder identity: no cgroup directory
		// is known to watch, so the exact generated unit name gets a bounded
		// checked stop and verification instead.
		err = errors.Join(err, b.stopGeneratedUnit(grace/2, grace/2))
	}
	err = errors.Join(err, b.terminateLauncher(grace/2))
	return err
}

// terminateLauncher ends ownership of the launcher process after every bounded
// cleanup window has run. It first re-checks the wait channel without
// blocking: a launcher that exited during the stderr-drain or unit-cleanup
// windows still contributes its exit result as evidence, and a closed, drained
// channel means the first wait already captured the result, so it is never
// overwritten and no signal is sent. Only a launcher still running at that
// point is terminated and joined within a bound; one that cannot be reaped in
// that window is an explicit failure, because an owned process outliving the
// runner is a leak, not a diagnostic.
func (b *platformRunner) terminateLauncher(join time.Duration) error {
	if b.launcher == nil || b.launcher.Process == nil {
		return nil
	}
	select {
	case waitErr, ok := <-b.exited:
		if ok {
			b.launcherExit = waitErr
		}
		return nil
	default:
	}
	if err := b.launcher.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("terminate launcher: %w", err)
	}
	select {
	case waitErr, ok := <-b.exited:
		if ok {
			b.launcherExit = waitErr
		}
		return nil
	case <-time.After(join):
		return fmt.Errorf("launcher pid %d did not exit within %s of termination; scope unit %s is not reaped", b.launcher.Process.Pid, join, b.unit)
	}
}

// unitStoppedStates reports whether a systemctl show LoadState/ActiveState
// pair alone proves the named unit holds no processes: a unit that is not
// found (never loaded, or an unloaded transient) or inactive is gone. A
// failed unit is deliberately not accepted here: systemd moves a scope to
// failed while its processes remain when they survive termination, so a
// failed state requires the separate process-emptiness proof in
// unitProcessesEmpty before it can count as stopped.
func unitStoppedStates(load, active string) bool {
	return load == "not-found" || active == "inactive"
}

// systemctlOutputJoinCap caps the WaitDelay granted to a systemctl client to
// close its output pipes after the client exits or its deadline kills it.
// Without a WaitDelay, Cmd.Wait blocks on output-pipe EOF, so a grandchild
// that inherited the pipes and keeps them open would delay the cleanup
// window indefinitely past the deadline.
const systemctlOutputJoinCap = 250 * time.Millisecond

// runUserSystemctl runs one bounded systemctl --user invocation and returns
// its combined output. The bound covers the whole invocation lifecycle, not
// only the client process: the deadline kills the client and a WaitDelay
// (the timeout, capped at systemctlOutputJoinCap) then force-closes its
// output pipes, so inherited writers cannot extend the window. Deadline or
// join expiry is reported instead of waited out: killing the client cannot
// abort a manager-side stop, so callers verify afterwards.
func runUserSystemctl(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...)
	cmd.WaitDelay = min(timeout, systemctlOutputJoinCap)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		return string(out), fmt.Errorf("systemctl --user %s did not finish within %s", strings.Join(args, " "), timeout)
	}
	return string(out), err
}

func capSystemctlOutput(text string) string {
	text = strings.TrimSpace(text)
	if len(text) > 200 {
		return text[:200] + "..."
	}
	return text
}

// cgroupFSRoot is the unified cgroup v2 mount used for unit process-emptiness
// proofs. It is a variable only so tests can point it at fixture directories.
var cgroupFSRoot = "/sys/fs/cgroup"

// unitProcessesEmpty proves whether the named unit's control group holds no
// processes, reading the kernel's cgroup.events populated counter through the
// unit's reported ControlGroup path. This is the evidence a failed unit state
// cannot supply, so a failed state is only accepted with this proof in hand.
func unitProcessesEmpty(timeout time.Duration, unit string) (bool, error) {
	out, err := runUserSystemctl(timeout, "show", unit, "--property=ControlGroup", "--value")
	if err != nil {
		return false, fmt.Errorf("control group query: %v %s", err, capSystemctlOutput(out))
	}
	path := strings.TrimSpace(out)
	if path == "" {
		return false, errors.New("unit reported no control group")
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false, fmt.Errorf("invalid control group path %q", path)
	}
	m, err := readCounters(filepath.Join(cgroupFSRoot, path), "cgroup.events")
	if err != nil {
		return false, fmt.Errorf("cgroup.events: %v", err)
	}
	if v, ok := m["populated"]; ok {
		return v == 0, nil
	}
	return false, errors.New("cgroup.events missing populated counter")
}

// stopGeneratedUnit performs the bounded, checked teardown of the transient
// scope unit this runner itself named at construction. It runs only when
// initialization failed before holder identity existed, so no cgroup directory
// is available to watch. The only identity used is the generated unit name,
// never holder output, and stopping exactly that unit can never target the
// caller or shared cgroup domains. systemd documents that stop fails when a
// unit is not loaded, so the stop exit status alone decides nothing: a bounded
// verification of the unit's LoadState/ActiveState decides, treating a unit
// that is not found or inactive as gone. A failed unit is not itself proof of
// emptiness -- systemd moves a scope to failed while its processes remain
// when they survive termination -- so a failed state is accepted only after
// the kernel's cgroup.events populated counter proves the unit's control
// group empty. Anything else -- including a state that cannot be queried
// within the bound -- is an explicit reported failure carrying the observed
// state, emptiness evidence and stop evidence rather than hidden.
func (b *platformRunner) stopGeneratedUnit(stopBudget, verifyBudget time.Duration) error {
	stopOut, stopErr := runUserSystemctl(stopBudget, "stop", b.unit)
	deadline := time.Now().Add(verifyBudget)
	var load, active, stateOut string
	var stateErr, emptyErr error
	for {
		stateOut, stateErr = runUserSystemctl(max(time.Duration(0), time.Until(deadline)), "show", b.unit, "--property=LoadState", "--property=ActiveState", "--value")
		if stateErr == nil {
			if lines := strings.Split(strings.TrimSpace(stateOut), "\n"); len(lines) == 2 {
				load, active = lines[0], lines[1]
				if unitStoppedStates(load, active) {
					return nil
				}
				if active == "failed" {
					empty, err := unitProcessesEmpty(max(time.Duration(0), time.Until(deadline)), b.unit)
					if err == nil && empty {
						return nil
					}
					if err == nil {
						err = errors.New("cgroup.events reports processes remain")
					}
					emptyErr = err
				}
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(min(5*time.Millisecond, time.Until(deadline)))
	}
	var parts []string
	if load != "" || active != "" {
		parts = append(parts, fmt.Sprintf("state %s/%s", load, active))
	} else if trimmed := capSystemctlOutput(stateOut); trimmed != "" {
		parts = append(parts, fmt.Sprintf("state %s", trimmed))
	}
	if stateErr != nil {
		parts = append(parts, fmt.Sprintf("state query: %v %s", stateErr, capSystemctlOutput(stateOut)))
	}
	if emptyErr != nil {
		parts = append(parts, fmt.Sprintf("processes not proven empty: %v", emptyErr))
	}
	if stopErr != nil {
		parts = append(parts, fmt.Sprintf("stop: %v %s", stopErr, capSystemctlOutput(stopOut)))
	}
	return fmt.Errorf("scope unit %s not verified stopped%s", b.unit, strings.Join(parts, "; "))
}

// endDiagnostics ends launcher stderr capture and joins the drainer on every
// cleanup path, setup and cleanup timeouts included. The runner owns the read
// endpoint: closing it fails an outstanding read, so a drainer blocked by a
// launcher or descendant still holding the write end open (no EOF) joins
// instead of waiting indefinitely for EOF or the launcher process. Buffer
// fields are read only after the drainer joined, honoring the limitedBuffer
// single-writer contract. The natural-EOF window keeps at least half the
// grace so diagnostics already written by an exited launcher still propagate
// before a forced close; the forced join then gets a full grace, mirroring
// the execution cleanup budget of at most three grace periods. Copy results
// are not failures: stderr is diagnostics, and a forced close naturally
// yields an expected file-already-closed error.
func (b *platformRunner) endDiagnostics(grace, spent time.Duration) error {
	if b.diagDone == nil {
		return nil
	}
	select {
	case <-b.diagDone:
	case <-time.After(max(max(time.Duration(0), grace-spent), grace/2)):
		if err := b.diagPipe.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			return err
		}
		select {
		case <-b.diagDone:
		case <-time.After(grace):
			return fmt.Errorf("launcher stderr drainer did not join within %s", grace)
		}
	}
	b.launcherStderr = string(b.diagBuf.Bytes())
	b.launcherStderrTrunc = b.diagBuf.truncated
	if err := b.diagPipe.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}

// launcherDiagnostics formats retained launcher evidence for an
// initialization failure: the capped stderr prefix (truncation marked with the
// cap, whitespace-only prefixes still reported as present) and the actual
// launcher exit error when the launcher exited. It
// returns nil when neither carries information, so successful initialization
// is unaffected and a holder that kills its own scope can never turn a
// successful close into a failure solely through its expected launcher exit
// status. Call it only after close joined the capture drainer.
func (b *platformRunner) launcherDiagnostics() error {
	var parts []string
	if raw := b.launcherStderr; raw != "" {
		// Presence and truncation evidence survive independently of trimmed
		// content: a whitespace-only capped prefix stays distinguishable from
		// absent stderr, and the truncation marker never disappears behind a
		// trimmed-empty prefix.
		text := strings.TrimSpace(raw)
		if text == "" {
			text = fmt.Sprintf("%d whitespace-only stderr bytes", len(raw))
		}
		if b.launcherStderrTrunc {
			text = fmt.Sprintf("%s [launcher stderr truncated at %d-byte cap]", text, b.diagBuf.capBytes)
		}
		parts = append(parts, fmt.Sprintf("launcher stderr: %q", text))
	}
	if b.launcherExit != nil {
		parts = append(parts, fmt.Sprintf("launcher exit: %v", b.launcherExit))
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, "; "))
}
func readCounters(dir, name string) (map[string]uint64, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	m := make(map[string]uint64)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("malformed %s: %q", name, line)
		}
		n, e := strconv.ParseUint(fields[1], 10, 64)
		if e != nil {
			return nil, e
		}
		m[fields[0]] = n
	}
	return m, nil
}

// taskEvents requires the breach counter; an absent counter is not a safe zero.
func taskEvents(dir string) (uint64, error) {
	m, err := readCounters(dir, "pids.events")
	if err != nil {
		return 0, err
	}
	n, ok := m["max"]
	if !ok {
		return 0, errors.New("missing pids.events max counter")
	}
	return n, nil
}

func readPeak(dir, name string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}
func (b *platformRunner) peaks() (uint64, uint64) {
	mem, _ := readPeak(b.dir, "memory.peak")
	tasks, _ := readPeak(b.dir, "pids.peak")
	return mem, tasks
}
func waitEmpty(dir string, grace time.Duration) error {
	deadline := time.Now().Add(grace)
	for {
		m, err := readCounters(dir, "cgroup.events")
		if err != nil {
			return err
		}
		v, ok := m["populated"]
		if !ok {
			return errors.New("missing populated counter")
		}
		if v == 0 {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("cgroup remains populated: %s", dir)
		}
		time.Sleep(min(5*time.Millisecond, time.Until(deadline)))
	}
}
func readMeasurements(dir string, res *Result) error {
	var err, one error
	res.MemoryPeakBytes, one = readPeak(dir, "memory.peak")
	err = errors.Join(err, one)
	res.PidsPeak, one = readPeak(dir, "pids.peak")
	err = errors.Join(err, one)
	m, one := readCounters(dir, "memory.events")
	err = errors.Join(err, one)
	res.MemoryEvents = MemoryEvents{Low: m["low"], High: m["high"], Max: m["max"], OOM: m["oom"], OOMKill: m["oom_kill"], OOMGroupKill: m["oom_group_kill"]}
	res.PidsEventsMax, one = taskEvents(dir)
	err = errors.Join(err, one)
	m, one = readCounters(dir, "cpu.stat")
	err = errors.Join(err, one)
	res.CPUStat = CPUStat{UsageUsec: m["usage_usec"], UserUsec: m["user_usec"], SystemUsec: m["system_usec"], NrPeriods: m["nr_periods"], NrThrottled: m["nr_throttled"], ThrottledUsec: m["throttled_usec"]}
	return err
}
func (b *platformRunner) run(ctx context.Context, r *Runner, spec Spec, seq uint64, res *Result) (err error) {
	leaf := filepath.Join(b.dir, fmt.Sprintf("run-%d", seq))
	res.LeafCgroup = leaf
	if err = os.Mkdir(leaf, 0755); err != nil {
		return err
	}
	if err = configureLeaf(leaf, r.cfg.Profile); err != nil {
		return errors.Join(err, os.Remove(leaf))
	}
	out, ow, err := os.Pipe()
	if err != nil {
		return errors.Join(err, os.Remove(leaf))
	}
	stderr, ew, err := os.Pipe()
	if err != nil {
		out.Close()
		ow.Close()
		return errors.Join(err, os.Remove(leaf))
	}
	defer out.Close()
	defer stderr.Close()
	cmd := exec.Command(spec.Binary, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdout = ow
	cmd.Stderr = ew
	// Serialize the final launch decision with Close and poison transitions.
	r.mu.Lock()
	if r.closed || r.poisoned {
		err = fmt.Errorf("%w: runner closed or poisoned", ErrUnavailable)
	} else if ctx.Err() != nil {
		err = ctx.Err()
	} else if err = checkActualMemoryPolicy(strings.TrimPrefix(b.dir, "/sys/fs/cgroup")); err == nil {
		err = startInLeaf(cmd, leaf)
	}
	r.mu.Unlock()
	ow.Close()
	ew.Close()
	if err != nil {
		return errors.Join(err, os.Remove(leaf))
	}
	res.Launched = true
	overflow := make(chan struct{}, 1)
	notify := func() {
		select {
		case overflow <- struct{}{}:
		default:
		}
	}
	stdoutBuf := &limitedBuffer{capBytes: r.cfg.Profile.StdoutBytes, onExceed: notify}
	stderrBuf := &limitedBuffer{capBytes: r.cfg.Profile.StderrBytes, onExceed: notify}
	drained := make(chan error, 2)
	go func() { _, e := io.Copy(stdoutBuf, out); drained <- e }()
	go func() { _, e := io.Copy(stderrBuf, stderr); drained <- e }()
	waited := make(chan *os.ProcessState, 1)
	go func() { _ = cmd.Wait(); waited <- cmd.ProcessState }()
	timer := time.NewTimer(r.cfg.Profile.WallTime)
	defer timer.Stop()
	var state *os.ProcessState
	var deadline, canceled bool
	kill := func() error {
		if r.cfg.KillLeafHook != nil {
			return r.cfg.KillLeafHook(leaf)
		}
		return writeControl(leaf, "cgroup.kill", "1")
	}
	// Each leaf is new, so any max event is a breach. Poll inline: no
	// monitor goroutine can outlive execution or race leaf removal/Close.
	taskPoll := time.NewTicker(5 * time.Millisecond)
	defer taskPoll.Stop()
monitor:
	for {
		select {
		case state = <-waited:
		case <-taskPoll.C:
			n, e := taskEvents(leaf)
			if e == nil && n == 0 {
				continue
			}
			err = errors.Join(e, kill())
		case <-overflow:
			err = kill()
		case <-timer.C:
			deadline = true
			err = kill()
		case <-ctx.Done():
			canceled = true
			err = kill()
		case <-r.done:
			canceled = true
			err = kill()
		}
		break monitor
	}
	taskPoll.Stop()
	if state == nil {
		select {
		case state = <-waited:
		case <-time.After(r.cfg.Grace):
			err = errors.Join(err, errors.New("child wait exceeded grace"))
		}
	}
	// Always sweep, including normal parent exits with background descendants.
	err = errors.Join(err, kill())
	drainTimer := time.NewTimer(r.cfg.Grace)
	drains := 0
	for drains < 2 {
		select {
		case e := <-drained:
			err = errors.Join(err, e)
			drains++
		case <-drainTimer.C:
			err = errors.Join(err, errors.New("pipe drain exceeded grace"))
			out.Close()
			stderr.Close()
			goto drainEnd
		}
	}
drainEnd:
	drainTimer.Stop()
	// Only inspect buffers whose writers have joined. Closing local pipes makes
	// outstanding copies return; no fields are read concurrently on timeout.
	if drains == 2 {
		res.Stdout = stdoutBuf.Bytes()
		res.Stderr = stderrBuf.Bytes()
		res.StdoutTruncated = stdoutBuf.truncated
		res.StderrTruncated = stderrBuf.truncated
	}
	err = errors.Join(err, waitEmpty(leaf, r.cfg.Grace), readMeasurements(leaf, res), os.Remove(leaf))
	if state != nil {
		res.ExitCode = state.ExitCode()
		if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			res.Signal = status.Signal().String()
		}
	}
	switch {
	case err != nil:
		res.Outcome = OutcomeTerminationFailed
		r.mu.Lock()
		r.poisoned = true
		r.mu.Unlock()
	case res.MemoryEvents.OOMKill > 0 || res.MemoryEvents.OOMGroupKill > 0 || (res.MemoryEvents.OOM > 0 && res.Signal == syscall.SIGKILL.String()):
		res.Outcome = OutcomeMemoryLimit
	case res.PidsEventsMax > 0:
		res.Outcome = OutcomeTasksLimit
	case res.StdoutTruncated || res.StderrTruncated:
		res.Outcome = OutcomeOutputLimit
	case deadline:
		res.Outcome = OutcomeDeadlineExceeded
	case canceled:
		res.Outcome = OutcomeCanceled
		err = ctx.Err()
		if err == nil {
			err = fmt.Errorf("%w: runner closed", ErrUnavailable)
		}
	case res.Signal != "":
		res.Outcome = OutcomeSignaled
	default:
		res.Outcome = OutcomeExited
	}
	return err
}
