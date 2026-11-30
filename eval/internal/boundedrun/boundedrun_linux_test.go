//go:build linux

package boundedrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestParseUnifiedCgroupPath(t *testing.T) {
	for _, tt := range []struct{ data, want string }{
		{"1:net_cls:/\n0::/user.slice/test.scope\n", "/user.slice/test.scope"},
		{"0::/\n", "/"}, {"1:net_cls:/\n", ""}, {"0::relative\n", ""},
	} {
		got, err := parseUnifiedCgroupPath([]byte(tt.data))
		if got != tt.want || (err != nil) != (tt.want == "") {
			t.Fatalf("%q: %q %v", tt.data, got, err)
		}
	}
}
func TestScopeSeparation(t *testing.T) {
	for _, tt := range []struct {
		caller, scope string
		want          bool
	}{
		{"/app/gateway", "/app/runner", true}, {"/app/gateway", "/app/gateway-other", true},
		{"/app/gateway", "/app/gateway", false}, {"/app/gateway", "/app/gateway/child", false},
		{"/app/gateway", "/app", false}, {"/", "/app", false},
		{"/app/other", "/app/hermes-gateway.service/child", false},
	} {
		if got := separatedScope(tt.caller, tt.scope); got != tt.want {
			t.Fatalf("%+v = %v", tt, got)
		}
	}
}
func TestSharedMemoryPolicy(t *testing.T) {
	for _, tt := range []struct {
		name, caller, scope, limit, group, nestedLimit, nestedGroup, rootLimit, rootGroup string
		verifiedRoot                                                                      bool
		wantErr                                                                           bool
	}{
		{"lower_shared_limit", "/app/caller", "/app/runner", "1", "1", "max", "0", "", "", true, true},
		{"large_shared_limit", "/app/caller", "/app/runner", "18446744073709551615", "1", "max", "0", "", "", true, true},
		{"unlimited_group", "/app/caller", "/app/runner", "max", "1", "max", "0", "", "", true, false},
		{"finite_no_group", "/app/caller", "/app/runner", "1", "0", "max", "0", "", "", true, false},
		{"unlimited_no_group", "/app/caller", "/app/runner", "max", "0", "max", "0", "", "", true, false},
		{"bad_limit", "/app/caller", "/app/runner", "-1", "0", "max", "0", "", "", true, true},
		{"overflow_limit", "/app/caller", "/app/runner", "18446744073709551616", "0", "max", "0", "", "", true, true},
		{"missing_limit", "/app/caller", "/app/runner", "", "0", "max", "0", "", "", true, true},
		{"bad_group", "/app/caller", "/app/runner", "max", "2", "max", "0", "", "", true, true},
		{"missing_group", "/app/caller", "/app/runner", "max", "", "max", "0", "", "", true, true},
		{"unreadable_group", "/app/caller", "/app/runner", "max", "directory", "max", "0", "", "", true, true},
		{"outer_ancestor", "/app/nested/caller", "/app/nested/runner", "1", "1", "max", "0", "", "", true, true},
		{"nested_safe", "/app/nested/caller", "/app/nested/runner", "max", "0", "max", "0", "", "", true, false},
		{"nested_group_outer_limit", "/app/nested/caller", "/app/nested/runner", "1", "0", "max", "1", "", "", true, true},
		{"nested_group_all_unlimited", "/app/nested/caller", "/app/nested/runner", "max", "0", "max", "1", "", "", true, false},
		{"outer_group_inner_limit", "/app/nested/caller", "/app/nested/runner", "max", "1", "1", "0", "", "", true, false},
		{"nonshared_group_outer_limit", "/app/caller", "/app/nested/runner", "1", "0", "max", "1", "", "", true, false},
		{"scope_boundary", "/application/caller", "/app/runner", "1", "1", "max", "0", "", "", true, false},
		{"overlap", "/app/caller", "/app/caller/runner", "max", "0", "max", "0", "", "", true, true},
		{"reverse_overlap", "/app/caller", "/app", "max", "0", "max", "0", "", "", true, true},
		{"same", "/app/caller", "/app/caller", "max", "0", "max", "0", "", "", true, true},
		{"gateway", "/app/caller", "/app/hermes-gateway.service/runner", "max", "0", "max", "0", "", "", true, true},
		{"unclean_scope", "/app/caller", "/app/../runner", "max", "0", "max", "0", "", "", true, true},
		{"visible_enforcing_root", "/caller", "/runner", "max", "0", "max", "0", "1", "1", true, true},
		{"visible_enforcing_root_unverified", "/caller", "/runner", "max", "0", "max", "0", "1", "1", false, true},
		{"nested_shared_group_finite_root", "/app/caller", "/app/runner", "max", "1", "max", "0", "1", "0", true, true},
		{"root_group_inner_finite", "/app/caller", "/app/runner", "1", "0", "max", "0", "max", "1", true, false},
		{"root_finite_no_group", "/app/caller", "/app/runner", "max", "0", "max", "0", "1", "0", true, false},
		{"root_files_missing_unverified", "/app/caller", "/app/runner", "max", "0", "max", "0", "", "", false, true},
		{"root_files_missing_native_common_path", "/app/caller", "/app/runner", "max", "0", "max", "0", "", "", true, false},
		{"root_bad_limit", "/app/caller", "/app/runner", "max", "0", "max", "0", "-1", "0", true, true},
		{"root_bad_group", "/app/caller", "/app/runner", "max", "0", "max", "0", "max", "2", true, true},
		{"root_unreadable_group", "/app/caller", "/app/runner", "max", "0", "max", "0", "max", "directory", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for dir, controls := range map[string][2]string{"": {tt.rootLimit, tt.rootGroup}, "app": {tt.limit, tt.group}, "app/nested": {tt.nestedLimit, tt.nestedGroup}} {
				path := filepath.Join(root, dir)
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
				for i, name := range []string{"memory.max", "memory.oom.group"} {
					if controls[i] == "" {
						continue
					}
					var err error
					if controls[i] == "directory" {
						err = os.Mkdir(filepath.Join(path, name), 0700)
					} else {
						err = os.WriteFile(filepath.Join(path, name), []byte(controls[i]+"\n"), 0600)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			err := checkSharedMemoryPolicy(root, tt.caller, tt.scope, tt.verifiedRoot)
			if (err != nil) != tt.wantErr || err != nil && !errors.Is(err, ErrUnavailable) {
				t.Fatalf("admission: %v, want refusal=%v", err, tt.wantErr)
			}
		})
	}
}

// pointRootViewAt redirects the kernel root-view verification at fixture
// namespace-identity and mount-state files, restoring the real paths on
// cleanup.
func pointRootViewAt(t *testing.T, nsTarget, mountinfo string) {
	t.Helper()
	dir := t.TempDir()
	ns, mi := filepath.Join(dir, "self-ns"), filepath.Join(dir, "mountinfo")
	if nsTarget != "" {
		if err := os.Symlink(nsTarget, ns); err != nil {
			t.Fatal(err)
		}
	}
	if mountinfo != "" {
		if err := os.WriteFile(mi, []byte(mountinfo), 0600); err != nil {
			t.Fatal(err)
		}
	}
	oldNS, oldMI := selfCgroupNSPath, mountInfoPath
	selfCgroupNSPath, mountInfoPath = ns, mi
	t.Cleanup(func() { selfCgroupNSPath, mountInfoPath = oldNS, oldMI })
}

// nativeMounts is the native host's own mount state, including a legacy v1
// hierarchy mounted under the unified root: the one admitted submount class,
// a cgroup v1 hierarchy rooted at its own root, masks no unified control
// files outside its own subtree and exposes none inside it.
const nativeMounts = "37 28 0:31 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:9 - cgroup2 cgroup2 rw,nsdelegate,memory_recursiveprot\n" +
	"3179 37 0:71 / /sys/fs/cgroup/net_cls rw,relatime shared:2802 - cgroup net_cls rw,net_cls\n"

func TestUnifiedRootView(t *testing.T) {
	for _, tt := range []struct {
		name, ns, mountinfo string
		wantErr             bool
	}{
		{"native_complete_with_v1_submount", initCgroupNS, nativeMounts, false},
		{"native_read_only_mount", initCgroupNS, "37 28 0:31 / /sys/fs/cgroup ro,nosuid,nodev,noexec,relatime - cgroup2 cgroup2 rw,nsdelegate\n", false},
		{"namespaced_cgroup_ns", "cgroup:[4026532801]", nativeMounts, true},
		{"unlinked_ns_identity", "", nativeMounts, true},
		{"subtree_bind_root", initCgroupNS, "37 28 0:31 /machine.slice/docker-1a2b.scope /sys/fs/cgroup rw,relatime - cgroup2 cgroup2 rw,nsdelegate\n", true},
		{"no_cgroup2_mount", initCgroupNS, "3179 37 0:71 / /sys/fs/cgroup rw,relatime - cgroup net_cls rw,net_cls\n", true},
		{"tmpfs_overmount", initCgroupNS, nativeMounts + "515 37 0:22 / /sys/fs/cgroup rw,relatime - tmpfs tmpfs rw\n", true},
		{"masked_cgroup2_submount", initCgroupNS, nativeMounts + "516 37 0:31 / /sys/fs/cgroup/user.slice rw,relatime - cgroup2 cgroup2 rw\n", true},
		{"foreign_file_bind_over_root_policy", initCgroupNS, nativeMounts + "517 37 8:2 /fake/max /sys/fs/cgroup/memory.max rw,relatime - ext4 /dev/sda2 rw\n", true},
		{"foreign_file_bind_over_ancestor_max", initCgroupNS, nativeMounts + "518 37 8:2 /fake/max /sys/fs/cgroup/app/memory.max rw,relatime - ext4 /dev/sda2 rw\n", true},
		{"foreign_file_bind_over_ancestor_oom_group", initCgroupNS, nativeMounts + "519 37 8:2 /fake/group /sys/fs/cgroup/app/memory.oom.group rw,relatime - ext4 /dev/sda2 rw\n", true},
		{"foreign_dir_bind_over_ancestor", initCgroupNS, nativeMounts + "520 37 8:2 /fake/app /sys/fs/cgroup/app rw,relatime - ext4 /dev/sda2 rw\n", true},
		{"v1_file_bind_over_policy_file", initCgroupNS, nativeMounts + "521 37 0:71 /memory/memory.fail_cnt /sys/fs/cgroup/app/memory.max rw,relatime - cgroup memory rw,memory\n", true},
		{"legacy_v1_hierarchy_deep_submount", initCgroupNS, nativeMounts + "522 37 0:72 / /sys/fs/cgroup/app rw,relatime - cgroup memory rw,memory\n", false},
		{"foreign_mount_covering_unified", initCgroupNS, nativeMounts + "523 28 8:2 /fake/fs /sys/fs rw,relatime - ext4 /dev/sda2 rw\n", true},
		{"covering_ancestor_before_effective", initCgroupNS, "28 33 0:25 / /sys rw,nosuid,nodev,noexec,relatime shared:7 - sysfs sysfs rw\n" + nativeMounts, false},
		// Mount IDs are allocated from a reusable pool, so these controls
		// pin the topology semantics independent of numeric order: the
		// parent relation, not the ID, decides which mount is topmost and
		// which ancestor mounts the unified path actually traverses.
		{"truncated_stack_reused_lower_id", initCgroupNS, "37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n" +
			"36 37 0:31 /enforcing/visible /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", true},
		{"covering_ancestor_reused_lower_id", initCgroupNS, "28 1 0:25 / /sys rw - sysfs sysfs rw\n" +
			"37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n" +
			"27 28 8:2 /fake/sys /sys rw - ext4 /dev/sda2 rw\n", true},
		{"native_parent_id_above_effective", initCgroupNS, "523 1 0:25 / /sys rw - sysfs sysfs rw\n" +
			"37 523 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", false},
		{"full_chain_to_namespace_root", initCgroupNS, "33 2 252:1 / / rw,relatime - ext4 /dev/mapper/root rw\n" +
			"28 33 0:25 / /sys rw - sysfs sysfs rw\n" +
			"37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", false},
		{"covering_mount_at_namespace_root", initCgroupNS, "33 2 252:1 / / rw,relatime - ext4 /dev/mapper/root rw\n" +
			"28 33 0:25 / /sys rw - sysfs sysfs rw\n" +
			"37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n" +
			"27 33 8:2 /other/root / rw - ext4 /dev/sda2 rw\n", true},
		// The namespace root may legitimately report itself as its own parent
		// -- the sentinel proc_pid_mountinfo(5) field (2) permits for the
		// root of the mount namespace's mount tree -- and that self-relation
		// is not a stacked edge, so a complete native hierarchy under a
		// self-parented root stays admitted. A self-parented mount anywhere
		// else, an overmount over the self-parented root, and a
		// self-parented root the chain does not actually traverse are all
		// refused.
		{"namespace_root_self_parent", initCgroupNS, "33 33 252:1 / / rw,relatime - ext4 /dev/mapper/root rw\n" +
			"28 33 0:25 / /sys rw - sysfs sysfs rw\n" +
			"37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", false},
		{"covering_mount_over_self_parented_root", initCgroupNS, "33 33 252:1 / / rw,relatime - ext4 /dev/mapper/root rw\n" +
			"28 33 0:25 / /sys rw - sysfs sysfs rw\n" +
			"37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n" +
			"27 33 8:2 /other/root / rw - ext4 /dev/sda2 rw\n", true},
		{"self_parented_mount_off_root_path", initCgroupNS, "33 2 252:1 / / rw,relatime - ext4 /dev/mapper/root rw\n" +
			"28 28 0:25 / /sys rw - sysfs sysfs rw\n" +
			"37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", true},
		{"self_parented_root_off_chain", initCgroupNS, "33 33 252:1 / / rw,relatime - ext4 /dev/mapper/root rw\n" +
			"28 523 0:25 / /sys rw - sysfs sysfs rw\n" +
			"37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", true},
		{"stacked_complete_cgroup2_topmost", initCgroupNS, nativeMounts + "524 37 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", false},
		{"ambiguous_stack_at_unified", initCgroupNS, nativeMounts + "525 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", true},
		{"duplicate_mount_id", initCgroupNS, nativeMounts + "37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n", true},
		{"parent_cycle", initCgroupNS, "37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n" +
			"28 37 0:25 / /sys rw - sysfs sysfs rw\n", true},
		{"parent_mounted_off_unified_path", initCgroupNS, "37 40 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n" +
			"40 1 8:2 /srv /var/srv rw - ext4 /dev/sda2 rw\n", true},
		{"unparseable_mount_entry", initCgroupNS, nativeMounts + "garbage entry without separator\n", true},
		{"unreadable_mount_state", initCgroupNS, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pointRootViewAt(t, tt.ns, tt.mountinfo)
			err := checkUnifiedRootView()
			if (err != nil) != tt.wantErr || err != nil && !errors.Is(err, ErrUnavailable) {
				t.Fatalf("root view: %v, want refusal=%v", err, tt.wantErr)
			}
		})
	}
}

func TestNewRefusesUnverifiedRootView(t *testing.T) {
	pointRootViewAt(t, initCgroupNS, "37 28 0:31 /machine.slice/docker-1a2b.scope /sys/fs/cgroup rw,relatime - cgroup2 cgroup2 rw,nsdelegate\n")
	start := time.Now()
	_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: 50 * time.Millisecond})
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "roots at") {
		t.Fatalf("truncated root view admitted: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("refusal must precede launcher startup: %s (%v)", elapsed, err)
	}
}

func TestRunRefusesUnverifiedRootView(t *testing.T) {
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	// A namespaced identity alone must fail the per-execution guard even
	// though the real mount state remains native.
	pointRootViewAt(t, "cgroup:[4026532801]", "")
	marker := filepath.Join(t.TempDir(), "marker")
	spec := helperSpec("marker")
	spec.Env = append(spec.Env, "BOUNDED_MARKER="+marker)
	res, err := rn.Run(context.Background(), spec)
	if res.Launched || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "initial namespace") {
		t.Fatalf("per-execution guard admitted a truncated view: %+v %v", res, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("marker exists: refused work still launched")
	}
}

// A mount-state fixture that bind-mounts a foreign file over a shared
// ancestor's policy file must be refused at initialization, before any
// launcher process exists: the readable bind contents would otherwise
// impersonate the ancestor's real memory policy.
func TestNewRefusesPolicyDivertingMount(t *testing.T) {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	pointRootViewAt(t, initCgroupNS, string(mounts)+"900000 37 8:2 /fake/max /sys/fs/cgroup/user.slice/memory.max rw,relatime - ext4 /dev/sda2 rw\n")
	dir := t.TempDir()
	marker := filepath.Join(dir, "launcher-started")
	launcher := filepath.Join(dir, "launcher")
	script := "#!/bin/sh\nprintf started > '" + marker + "'\nexit 23\n"
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	_, err = New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: 100 * time.Millisecond, SystemdRun: launcher})
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "divert policy reads") {
		t.Fatalf("policy-diverting mount admitted at initialization: %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("launcher started despite a policy-file bind in the mount-state fixture")
	}
}

// A policy-file bind that appears in mount state after initialization must
// fail the per-execution guard before any target is launched.
func TestRunRefusesPolicyDivertingMount(t *testing.T) {
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	pointRootViewAt(t, initCgroupNS, string(mounts)+"900001 37 8:2 /fake/max /sys/fs/cgroup/user.slice/memory.max rw,relatime - ext4 /dev/sda2 rw\n")
	marker := filepath.Join(t.TempDir(), "target-started")
	spec := helperSpec("marker")
	spec.Env = append(spec.Env, "BOUNDED_MARKER="+marker)
	res, err := rn.Run(context.Background(), spec)
	if res.Launched || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "divert policy reads") {
		t.Fatalf("per-execution guard admitted a policy-diverting mount: launched=%t %v", res.Launched, err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("marker exists: refused work still launched")
	}
}

// A truncated cgroup2 mount stacked over the complete one at the unified
// path -- here with a reused, numerically lower mount ID -- must be refused
// at initialization before any launcher process exists: the parent relation
// makes it the topmost mount, presenting a subtree root while the complete
// hierarchy below it stays hidden.
func TestNewRefusesTruncatedStackMount(t *testing.T) {
	pointRootViewAt(t, initCgroupNS, "37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n"+
		"36 37 0:31 /enforcing/visible /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n")
	dir := t.TempDir()
	marker := filepath.Join(dir, "launcher-started")
	launcher := filepath.Join(dir, "launcher")
	script := "#!/bin/sh\nprintf started > '" + marker + "'\nexit 23\n"
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: 100 * time.Millisecond, SystemdRun: launcher})
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "roots at") {
		t.Fatalf("truncated stack admitted at initialization: %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("launcher started despite a topmost truncated-root mount-state fixture")
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("refusal must precede launcher startup: %s (%v)", elapsed, err)
	}
}

// The same stacked truncated root, appearing in mount state after
// initialization, must fail the per-execution guard before any target is
// launched.
func TestRunRefusesTruncatedStackMount(t *testing.T) {
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	pointRootViewAt(t, initCgroupNS, "37 28 0:31 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n"+
		"36 37 0:31 /enforcing/visible /sys/fs/cgroup rw - cgroup2 cgroup2 rw\n")
	marker := filepath.Join(t.TempDir(), "target-started")
	spec := helperSpec("marker")
	spec.Env = append(spec.Env, "BOUNDED_MARKER="+marker)
	res, err := rn.Run(context.Background(), spec)
	if res.Launched || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "roots at") {
		t.Fatalf("per-execution guard admitted a truncated stack: launched=%t %v", res.Launched, err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("marker exists: refused work still launched")
	}
}

// selfParentedNativeMounts is a complete native unified hierarchy whose
// namespace root reports itself as its own parent -- the sentinel
// proc_pid_mountinfo(5) field (2) permits for the root of the mount
// namespace's mount tree, which is not a stacked-mount edge.
const selfParentedNativeMounts = "33 33 252:1 / / rw,relatime - ext4 /dev/mapper/root rw\n" +
	"28 33 0:25 / /sys rw,relatime - sysfs sysfs rw\n" +
	"37 28 0:31 / /sys/fs/cgroup rw,relatime - cgroup2 cgroup2 rw\n"

// A complete native hierarchy whose namespace root reports itself as its own
// parent -- the sentinel proc_pid_mountinfo(5) permits for the root of the
// mount namespace's mount tree -- must not be mistaken at the initialization
// guard for an unresolvable stack: the launcher must actually start.
func TestNewAdmitsSelfParentedNamespaceRoot(t *testing.T) {
	pointRootViewAt(t, initCgroupNS, selfParentedNativeMounts)
	dir := t.TempDir()
	marker, launcher := filepath.Join(dir, "launcher-started"), filepath.Join(dir, "launcher")
	script := "#!/bin/sh\nprintf started > '" + marker + "'\nexit 23\n"
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	// The root-view gate refuses before the launcher process exists, so a
	// present marker proves admission; the launcher's deliberate nonzero
	// exit then fails holder-identity setup, which this test does not assert.
	_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: 100 * time.Millisecond, SystemdRun: launcher})
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("complete self-parented native topology blocked launcher startup: %v (%v)", statErr, err)
	}
	if err != nil && strings.Contains(err.Error(), "mount stack") {
		t.Fatalf("complete self-parented native topology refused: %v", err)
	}
}

// The same self-parented native root must admit at the per-execution guard:
// an initialized runner must launch the benign marker target.
func TestRunAdmitsSelfParentedNamespaceRoot(t *testing.T) {
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	pointRootViewAt(t, initCgroupNS, selfParentedNativeMounts)
	marker := filepath.Join(t.TempDir(), "target-started")
	spec := helperSpec("marker")
	spec.Env = append(spec.Env, "BOUNDED_MARKER="+marker)
	res, err := rn.Run(context.Background(), spec)
	if !res.Launched || err != nil {
		t.Fatalf("complete self-parented native topology blocked benign target: launched=%t outcome=%s err=%v", res.Launched, res.Outcome, err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("marker missing after admitted launch: %v", statErr)
	}
}

func assertDescendantGone(t *testing.T, output []byte) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(string(output)))
	if err != nil || pid <= 1 {
		t.Fatalf("missing descendant PID: %q", output)
	}
	deadline := time.Now().Add(time.Second)
	for {
		_, err = os.Stat(fmt.Sprintf("/proc/%d", pid))
		if os.IsNotExist(err) {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("descendant %d remains: %v", pid, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
func TestRunDescendantsReaped(t *testing.T) {
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	res, err := rn.Run(context.Background(), helperSpec("background"))
	if err != nil || res.Outcome != OutcomeExited || res.ExitCode != 0 || res.Elapsed >= 2*time.Second {
		t.Fatalf("%+v %v", res, err)
	}
	assertDescendantGone(t, res.Stdout)
	if _, err := os.Stat(res.LeafCgroup); !os.IsNotExist(err) {
		t.Fatal("leaf remains")
	}
}
func TestWaitGoneReportsLeak(t *testing.T) {
	err := waitScopeGone(t.TempDir(), "leaked.scope", 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "systemctl --user stop leaked.scope") {
		t.Fatal(err)
	}
}
func TestTaskEvents(t *testing.T) {
	for _, tt := range []struct {
		name, data string
		want       uint64
		wantErr    bool
	}{
		{"zero", "max 0\n", 0, false}, {"breach", "max 3\n", 3, false},
		{"missing_file", "", 0, true}, {"missing_counter", "other 0\n", 0, true},
		{"malformed", "max nope\n", 0, true}, {"partial", "max\n", 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.data != "" {
				if err := os.WriteFile(filepath.Join(dir, "pids.events"), []byte(tt.data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			n, err := taskEvents(dir)
			if n != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("events=%d err=%v", n, err)
			}
		})
	}
}
func requireOrSkipLinuxBackend(t *testing.T, cfg Config) *Runner {
	t.Helper()
	rn, err := New(cfg)
	if err != nil {
		if os.Getenv("GARP_REQUIRE_BOUNDEDRUN") == "1" {
			t.Fatal(err)
		}
		t.Skipf("live backend unavailable: %v", err)
	}
	t.Cleanup(func() {
		if err := rn.Close(); err != nil {
			t.Error(err)
		}
	})
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	caller, err := parseUnifiedCgroupPath(data)
	if err != nil {
		t.Fatal(err)
	}
	if !separatedScope(caller, strings.TrimPrefix(rn.backend.dir, "/sys/fs/cgroup")) {
		t.Fatalf("scope overlaps caller %s", caller)
	}
	return rn
}
func helperSpec(mode string) Spec {
	exe, _ := os.Executable()
	return Spec{Binary: exe, Args: []string{"-test.run=^TestBoundedRunHelperProcess$"}, Env: append(os.Environ(), "BOUNDED_HELPER="+mode, "GOMAXPROCS=2", "GORACE=atexit_sleep_ms=0")}
}
func TestBoundedRunHelperProcess(t *testing.T) {
	mode := os.Getenv("BOUNDED_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "memory":
		cmd := exec.Command("/bin/sleep", "30")
		if err := cmd.Start(); err != nil {
			os.Exit(4)
		}
		fmt.Println(cmd.Process.Pid)
		b := make([]byte, 32<<20)
		for i := range b {
			b[i] = byte(i)
		}
		time.Sleep(30 * time.Second)
		runtime.KeepAlive(b)
	case "tasks":
		for i := 0; i < 32; i++ {
			cmd := exec.Command("/bin/sleep", "30")
			if cmd.Start() != nil {
				break
			}
			if i == 0 {
				fmt.Println(cmd.Process.Pid)
			}
		}
		// A denied fork does not stop existing tasks from doing work.
		for {
		}
	case "spin":
		runtime.GOMAXPROCS(4)
		for i := 0; i < 4; i++ {
			go func() {
				for {
				}
			}()
		}
		time.Sleep(30 * time.Second)
	case "descendants", "background":
		cmd := exec.Command("/bin/sleep", "30")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if cmd.Start() != nil {
			os.Exit(4)
		}
		fmt.Println(cmd.Process.Pid)
		if mode == "background" {
			os.Exit(0)
		}
		time.Sleep(30 * time.Second)
	case "stdout_only", "stderr_only", "simultaneous":
		var wg sync.WaitGroup
		for i, f := range []*os.File{os.Stdout, os.Stderr} {
			if mode == "stdout_only" && i == 1 || mode == "stderr_only" && i == 0 {
				continue
			}
			wg.Add(1)
			go func(f *os.File) { defer wg.Done(); f.Write([]byte(strings.Repeat("x", 256<<10))) }(f)
		}
		wg.Wait()
	case "marker":
		os.WriteFile(os.Getenv("BOUNDED_MARKER"), []byte("launched"), 0600)
	case "sleep":
		time.Sleep(30 * time.Second)
	case "ok":
		time.Sleep(50 * time.Millisecond)
	default:
		os.Exit(5)
	}
	os.Exit(0)
}
func TestRunLimits(t *testing.T) {
	for _, tt := range []struct {
		name, mode string
		outcome    Outcome
		change     func(*Profile)
	}{
		{"memory", "memory", OutcomeMemoryLimit, func(p *Profile) { p.MemoryBytes = 16 << 20 }},
		{"tasks", "tasks", OutcomeTasksLimit, func(p *Profile) { p.MaxTasks = 16; p.WallTime = 10 * time.Second }},
		{"cpu_spin", "spin", OutcomeDeadlineExceeded, func(p *Profile) { p.CPUs = .2; p.WallTime = 400 * time.Millisecond }},
		{"wall", "sleep", OutcomeDeadlineExceeded, func(p *Profile) { p.WallTime = 300 * time.Millisecond }},
		{"descendants", "descendants", OutcomeDeadlineExceeded, func(p *Profile) { p.WallTime = 300 * time.Millisecond }},
		{"stdout_only", "stdout_only", OutcomeOutputLimit, func(p *Profile) { p.StdoutBytes = 16 << 10; p.StderrBytes = 8 << 10 }},
		{"stderr_only", "stderr_only", OutcomeOutputLimit, func(p *Profile) { p.StdoutBytes = 16 << 10; p.StderrBytes = 8 << 10 }},
		{"simultaneous", "simultaneous", OutcomeOutputLimit, func(p *Profile) { p.StdoutBytes = 16 << 10; p.StderrBytes = 8 << 10 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := DefaultProfile()
			p.WallTime = 2 * time.Second
			tt.change(&p)
			rn := requireOrSkipLinuxBackend(t, Config{Profile: p, Concurrency: 1, Grace: 300 * time.Millisecond})
			res, err := rn.Run(context.Background(), helperSpec(tt.mode))
			var limit *LimitError
			if !errors.As(err, &limit) || res.Outcome != tt.outcome {
				t.Fatalf("result %+v err %v", res, err)
			}
			if _, err := os.Stat(res.LeafCgroup); !os.IsNotExist(err) {
				t.Fatalf("leaf remains: %v", err)
			}
			if tt.mode == "memory" && (res.MemoryEvents.OOMKill+res.MemoryEvents.OOMGroupKill == 0 || res.MemoryPeakBytes == 0) {
				t.Fatal("missing OOM evidence")
			}
			if tt.mode == "memory" || tt.mode == "descendants" || tt.mode == "tasks" {
				assertDescendantGone(t, res.Stdout)
			}
			if (tt.mode == "sleep" || tt.mode == "descendants") && res.Elapsed >= 2*time.Second {
				t.Fatal("wall bound exceeded")
			}
			if res.Outcome == OutcomeOutputLimit && res.Elapsed >= 5*time.Second {
				t.Fatal("output termination bound exceeded")
			}
			t.Logf("scope=%s leaf=%s outcome=%s elapsed=%s memory_peak=%d oom=%+v pids_peak=%d pids_max=%d cpu=%+v", res.ScopeUnit, res.LeafCgroup, res.Outcome, res.Elapsed, res.MemoryPeakBytes, res.MemoryEvents, res.PidsPeak, res.PidsEventsMax, res.CPUStat)
			if tt.mode == "tasks" && (res.PidsEventsMax == 0 || res.Elapsed >= 2*time.Second) {
				t.Fatal("missing task evidence or delayed task termination")
			}
			if tt.mode == "spin" && (res.CPUStat.NrThrottled == 0 || res.CPUStat.ThrottledUsec == 0) {
				t.Fatal("missing throttle evidence")
			}
			if len(res.Stdout) > int(p.StdoutBytes) || len(res.Stderr) > int(p.StderrBytes) {
				t.Fatal("unbounded capture")
			}
			if tt.mode == "stdout_only" && !res.StdoutTruncated || tt.mode == "stderr_only" && !res.StderrTruncated || tt.mode == "simultaneous" && !(res.StdoutTruncated || res.StderrTruncated) {
				t.Fatal("missing truncation")
			}
		})
	}
}
func TestRunBinaryDigest(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{filepath.Join(base, "tool"): "cwd-copy", filepath.Join(target, "tool"): "target-copy"} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '"+text+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A relative PATH directory has both a harness executable and an entry decoy.
	for _, dir := range []string{base, target} {
		if err := os.Symlink(dir, filepath.Join(dir, "tools")); err != nil {
			t.Fatal(err)
		}
	}
	empty := t.TempDir()
	t.Chdir(base)
	normalPath := os.Getenv("PATH")
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	for _, tt := range []struct {
		name, binary, dir, want, path string
		errDot                        bool
	}{
		{"relative_other_dir", "./tool", target, "target-copy", target, false},
		{"relative_relative_dir", "./tool", "target", "target-copy", target, false},
		{"relative_default_dir", "./tool", "", "cwd-copy", target, false},
		{"absolute_other_dir", filepath.Join(base, "tool"), target, "cwd-copy", target, false},
		{"path_lookup", "tool", base, "target-copy", target, false},
		{"relative_path_decoy", "tool", target, "cwd-copy", "tools", false},
		{"relative_path_missing_decoy", "tool", empty, "cwd-copy", "tools", false},
		{"relative_path_errdot", "tool", target, "", "tools", true},
		{"explicit_tools_relative", "tools/tool", target, "target-copy", "tools", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PATH", tt.path+":"+normalPath)
			t.Setenv("GODEBUG", "execerrdot=0")
			if tt.errDot {
				t.Setenv("GODEBUG", "")
			}
			res, err := rn.Run(context.Background(), Spec{Binary: tt.binary, Dir: tt.dir})
			if tt.errDot {
				if !errors.Is(err, exec.ErrDot) || res.Launched || res.Outcome != OutcomeSetupFailed || res.BinarySHA256 != "" {
					t.Fatalf("ErrDot refusal: result=%+v err=%v", res, err)
				}
				return
			}
			path := filepath.Join(base, "tool")
			if tt.want == "target-copy" {
				path = filepath.Join(target, "tool")
			}
			wantHash, _, hashErr := FileSHA256(path)
			if hashErr != nil {
				t.Fatal(hashErr)
			}
			if err != nil || !res.Launched || res.Outcome != OutcomeExited || res.ExitCode != 0 || string(res.Stdout) != tt.want || res.BinarySHA256 != wantHash {
				t.Fatalf("stdout=%q digest=%s want=%s result=%+v err=%v", res.Stdout, res.BinarySHA256, wantHash, res, err)
			}
		})
	}
}

func TestRunInputDigests(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	child := filepath.Join(external, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{base, target} {
		if err := os.Symlink(child, filepath.Join(dir, "jump")); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []struct{ path, text string }{
		{filepath.Join(base, "tool"), "#!/bin/sh\nprintf 'cwd-copy'\n"},
		{filepath.Join(target, "tool"), "#!/bin/sh\nprintf 'target-copy'\n"},
		{filepath.Join(base, "fixture"), "harness"},
		{filepath.Join(target, "fixture"), "target"},
		{filepath.Join(external, "fixture"), "symlink-parent"},
		{filepath.Join(target, "only-target"), "exclusive"},
		{filepath.Join(base, "special"), "regular"},
	} {
		if err := os.WriteFile(f.path, []byte(f.text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// The special-kind refusal must resolve in Spec.Dir even though a regular
	// file with the same name exists in the harness cwd.
	if out, err := exec.Command("mkfifo", filepath.Join(target, "special")).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v %s", err, out)
	}
	t.Chdir(base)
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	for _, tt := range []struct {
		name, input, dir, wantFile string
		refuse                     bool
	}{
		{"relative_absolute_dir", "fixture", target, filepath.Join(target, "fixture"), false},
		{"relative_relative_dir", "fixture", "target", filepath.Join(target, "fixture"), false},
		{"relative_empty_dir", "fixture", "", filepath.Join(base, "fixture"), false},
		{"symlink_parent_absolute_dir", "jump/../fixture", target, filepath.Join(external, "fixture"), false},
		{"symlink_parent_relative_dir", "jump/../fixture", "target", filepath.Join(external, "fixture"), false},
		{"symlink_parent_empty_dir", "jump/../fixture", "", filepath.Join(external, "fixture"), false},
		{"absolute_input_other_dir", filepath.Join(base, "fixture"), target, filepath.Join(base, "fixture"), false},
		{"target_only_file", "only-target", target, filepath.Join(target, "only-target"), false},
		{"special_refusal_resolved_in_dir", "special", target, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, err := rn.Run(context.Background(), Spec{Binary: "./tool", Dir: tt.dir, Inputs: []string{tt.input}})
			if tt.refuse {
				if res.Launched || res.Outcome != OutcomeSetupFailed || !strings.Contains(fmt.Sprint(err), "not a regular file") {
					t.Fatalf("refusal = launched=%v outcome=%s err=%v", res.Launched, res.Outcome, err)
				}
				return
			}
			want, wantBytes, e := FileSHA256(tt.wantFile)
			if e != nil {
				t.Fatal(e)
			}
			if err != nil || !res.Launched || res.Outcome != OutcomeExited || res.ExitCode != 0 ||
				len(res.InputDigests) != 1 || res.InputDigests[0].SHA256 != want || res.InputDigests[0].Bytes != wantBytes || res.InputDigests[0].Path != tt.input {
				t.Fatalf("input=%s dir=%s digests=%+v want=%s result=%+v err=%v", tt.input, tt.dir, res.InputDigests, want, res, err)
			}
		})
	}
}

// Run the owner in a private process group: never signal the test harness's
// group. The real target and its child must disappear on both owner-death
// paths, while ordinary Close must still join and reap the owned launcher.
func TestScopeCleanupAfterOwnerTermination(t *testing.T) {
	if dir := os.Getenv("BOUNDED_OWNER_DIR"); dir != "" {
		rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
		identity := fmt.Sprintf("%s\n%s\n%d\n", rn.backend.dir, rn.backend.unit, rn.backend.launcher.Process.Pid)
		if err := os.WriteFile(filepath.Join(dir, "scope"), []byte(identity), 0600); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			rn.Run(context.Background(), Spec{Binary: "/bin/sh", Args: []string{"-c", "sleep 30 & echo $$ $! > \"$1\"; wait", "sh", filepath.Join(dir, "targets")}})
		}()
		var signal [1]byte
		if _, err := os.Stdin.Read(signal[:]); err != nil {
			t.Fatal(err)
		}
		if err := rn.Close(); err != nil {
			t.Fatal(err)
		}
		<-done
		if rn.backend.launcher.ProcessState == nil {
			t.Fatal("Close did not reap launcher")
		}
		return
	}
	// Probe availability before spawning the owner; children must not silently
	// skip and make a native regression look like a pass.
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	if err := rn.Close(); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"process_group", "pid_only", "close"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestScopeCleanupAfterOwnerTermination$")
			cmd.Env = append(os.Environ(), "BOUNDED_OWNER_DIR="+dir, "GARP_REQUIRE_BOUNDEDRUN=1", "GORACE=atexit_sleep_ms=0")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			t.Cleanup(func() { cmd.Process.Kill() })
			// Also stop the exact generated unit on assertion failure, so a
			// broken watchdog cannot leave the regression's target behind.
			unit := fmt.Sprintf("garp-boundedrun-%d-1.scope", cmd.Process.Pid)
			t.Cleanup(func() { runUserSystemctl(5*time.Second, "stop", unit) })
			readReady := func(name string) []byte {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					data, err := os.ReadFile(filepath.Join(dir, name))
					if err == nil && strings.HasSuffix(string(data), "\n") {
						return data
					}
					time.Sleep(5 * time.Millisecond)
				}
				t.Fatalf("owner did not report %s", name)
				return nil
			}
			identity := strings.Fields(string(readReady("scope")))
			if len(identity) != 3 || identity[1] != unit {
				t.Fatalf("invalid scope identity: %q", identity)
			}
			targets := strings.Fields(string(readReady("targets")))
			if len(targets) != 2 {
				t.Fatalf("invalid target identities: %q", targets)
			}
			pgid, err := syscall.Getpgid(cmd.Process.Pid)
			if err != nil || pgid != cmd.Process.Pid || pgid == syscall.Getpgrp() {
				t.Fatalf("unsafe owner group %d: %v", pgid, err)
			}
			launcher, err := strconv.Atoi(identity[2])
			if err != nil {
				t.Fatal(err)
			}
			launcherGroup, err := syscall.Getpgid(launcher)
			if err != nil || launcherGroup != launcher || launcherGroup == pgid {
				t.Fatalf("launcher not isolated: group=%d owner=%d err=%v", launcherGroup, pgid, err)
			}
			switch mode {
			case "process_group":
				err = syscall.Kill(-pgid, syscall.SIGKILL)
			case "pid_only":
				err = cmd.Process.Kill()
			case "close":
				_, err = stdin.Write([]byte{1})
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if (err == nil) != (mode == "close") {
					t.Fatalf("unexpected owner exit: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("owner did not exit")
			}
			if err := waitScopeGone(identity[0], unit, 3*time.Second); err != nil {
				t.Fatal(err)
			}
			for _, pid := range targets {
				assertDescendantGone(t, []byte(pid))
			}
			t.Logf("owner=%d launcher=%d scope=%s targets=%v cleaned", pgid, launcher, unit, targets)
		})
	}
}

func TestRunContextCancel(t *testing.T) {
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(150*time.Millisecond, cancel)
	res, err := rn.Run(ctx, helperSpec("descendants"))
	if !errors.Is(err, context.Canceled) || res.Outcome != OutcomeCanceled {
		t.Fatalf("%+v %v", res, err)
	}
	assertDescendantGone(t, res.Stdout)
	if _, err := os.Stat(res.LeafCgroup); !os.IsNotExist(err) {
		t.Fatal("leaf remains")
	}
}
func TestRunOrdinaryProgramTinyLimit(t *testing.T) {
	for _, mem := range []bool{false, true} {
		t.Run(map[bool]string{false: "output", true: "memory"}[mem], func(t *testing.T) {
			p := DefaultProfile()
			p.StdoutBytes = 512
			spec := Spec{Binary: "/bin/echo", Args: []string{strings.Repeat("x", 2048)}}
			want := OutcomeOutputLimit
			if mem {
				p.MemoryBytes = 256 << 10
				want = OutcomeMemoryLimit
				spec = helperSpec("ok")
			}
			rn := requireOrSkipLinuxBackend(t, Config{Profile: p, Concurrency: 1})
			res, err := rn.Run(context.Background(), spec)
			if res.Outcome != want || !errors.Is(err, ErrResourceLimit) {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}
func TestNewUnavailable(t *testing.T) {
	_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, SystemdRun: "/nonexistent/systemd-run"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
func TestNewRefusesMissingKillPrimitive(t *testing.T) {
	leaf := t.TempDir()
	for _, name := range []string{"cgroup.procs", "cgroup.events"} {
		if err := os.WriteFile(filepath.Join(leaf, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkCapabilities(leaf); err == nil || !strings.Contains(err.Error(), "cgroup.kill") {
		t.Fatalf("missing kill capability accepted: %v", err)
	}
	if err := writeControl(leaf, "cgroup.kill", "1"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(leaf, "cgroup.kill")); !os.IsNotExist(err) {
		t.Fatal("missing kill file was created")
	}
	_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, CgroupRoot: t.TempDir(), Grace: 200 * time.Millisecond})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

// Fake launchers verify that initialization failures retain the launcher's
// capped stderr prefix and actual exit error instead of only the missing
// holder identity: a rejected user-bus connection, for example, must stay
// visible in the ErrUnavailable failure. Each fake-launcher case points the
// root-view gate at the native-view fixture so the launcher diagnostics stay
// exercised even on hosts whose own namespace or mount state the gate would
// refuse; the live backend case deliberately keeps the real root-view and
// backend checks.
func TestNewSetupDiagnostics(t *testing.T) {
	newFakeLauncher := func(t *testing.T, script string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "launcher")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	grace := 250 * time.Millisecond
	t.Run("exit_with_stderr", func(t *testing.T) {
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		launcher := newFakeLauncher(t, "echo 'Failed to connect to user bus: assessment sentinel' >&2\nexit 42\n")
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"holder did not report PID", "launcher stderr", "Failed to connect to user bus: assessment sentinel", "launcher exit", "exit status 42"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("setup error missing %q: %v", want, err)
			}
		}
	})
	t.Run("stderr_truncated_at_cap", func(t *testing.T) {
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		p := DefaultProfile()
		p.StderrBytes = 64
		text := "truncation-head:" + strings.Repeat("a", 256) + "truncation-tail"
		launcher := newFakeLauncher(t, "printf '%s' '"+text+"' >&2\nexit 3\n")
		_, err := New(Config{Profile: p, Concurrency: 1, Grace: grace, SystemdRun: launcher})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		want := "truncation-head:" + strings.Repeat("a", 64-len("truncation-head:"))
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("missing retained prefix: %v", err)
		}
		for _, over := range []string{"truncation-tail", strings.Repeat("a", 200)} {
			if strings.Contains(err.Error(), over) {
				t.Fatalf("retained launcher stderr exceeded cap: %v", err)
			}
		}
		if !strings.Contains(err.Error(), "launcher stderr truncated at 64-byte cap") {
			t.Fatalf("missing truncation marker: %v", err)
		}
	})
	t.Run("partial_identity", func(t *testing.T) {
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		launcher := newFakeLauncher(t, "echo 4242\necho 'partial sentinel' >&2\nexit 7\n")
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"holder did not report cgroup", "partial sentinel", "exit status 7"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("setup error missing %q: %v", want, err)
			}
		}
	})
	t.Run("timeout_inherited_writer", func(t *testing.T) {
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		marker := filepath.Join(t.TempDir(), "writer-pid")
		launcher := newFakeLauncher(t, "echo 'inherited-writer sentinel' >&2\nsleep 30 &\necho $! > '"+marker+"'\nexit 0\n")
		start := time.Now()
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"timed out discovering delegated holder", "inherited-writer sentinel"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("setup error missing %q: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "drainer did not join") {
			t.Fatalf("joined cleanup lost finiteness: %v", err)
		}
		if elapsed >= 5*grace {
			t.Fatalf("setup timeout cleanup not finite: %s (%v)", elapsed, err)
		}
		data, rerr := os.ReadFile(marker)
		if rerr != nil {
			t.Fatal(rerr)
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(data)))
		if perr != nil {
			t.Fatal(perr)
		}
		if kerr := syscall.Kill(pid, syscall.SIGKILL); kerr != nil {
			t.Fatal(kerr)
		}
		assertDescendantGone(t, data)
	})
	t.Run("cleanup_timeout_exit_evidence", func(t *testing.T) {
		// The launcher outlives the first holder wait but exits before the
		// forced stderr close: its exit evidence must survive the bounded
		// cleanup windows instead of being sampled only before them.
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		grace := 800 * time.Millisecond
		marker := filepath.Join(t.TempDir(), "writer-pid")
		launcher := newFakeLauncher(t, "exec 1>&-\necho 'late-exit sentinel' >&2\nsleep 30 &\necho $! > '"+marker+"'\nsleep 0.9\nexit 42\n")
		start := time.Now()
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"holder did not report PID", "holder did not exit", "late-exit sentinel", "launcher exit", "exit status 42"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("setup error missing %q: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "drainer did not join") {
			t.Fatalf("joined cleanup lost finiteness: %v", err)
		}
		if elapsed >= 5*grace {
			t.Fatalf("late-exit cleanup not finite: %s (%v)", elapsed, err)
		}
		data, rerr := os.ReadFile(marker)
		if rerr != nil {
			t.Fatal(rerr)
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(data)))
		if perr != nil {
			t.Fatal(perr)
		}
		if kerr := syscall.Kill(pid, syscall.SIGKILL); kerr != nil {
			t.Fatal(kerr)
		}
		assertDescendantGone(t, data)
	})
	t.Run("whitespace_prefix_keeps_truncation", func(t *testing.T) {
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		p := DefaultProfile()
		p.StderrBytes = 64
		text := strings.Repeat(" ", 64) + "hidden-tail-sentinel"
		launcher := newFakeLauncher(t, "printf '%s' '"+text+"' >&2\nexit 42\n")
		_, err := New(Config{Profile: p, Concurrency: 1, Grace: grace, SystemdRun: launcher})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"launcher stderr", "64 whitespace-only stderr bytes", "launcher stderr truncated at 64-byte cap", "launcher exit", "exit status 42"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("setup error missing %q: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "hidden-tail-sentinel") {
			t.Fatalf("retained launcher stderr exceeded cap: %v", err)
		}
	})
	t.Run("missing_executable", func(t *testing.T) {
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: filepath.Join(t.TempDir(), "absent")})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		if !strings.Contains(err.Error(), "start delegated scope") {
			t.Fatalf("missing-executable control changed: %v", err)
		}
		if strings.Contains(err.Error(), "launcher stderr") {
			t.Fatalf("no launcher ran, diagnostics must be absent: %v", err)
		}
	})
	t.Run("stalled_launcher_reaped", func(t *testing.T) {
		// A launcher that never reports identity and never exits must be
		// terminated and reaped by the time the constructor returns, with its
		// signal exit retained as evidence.
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		marker := filepath.Join(t.TempDir(), "launcher-pid")
		launcher := newFakeLauncher(t, "echo $$ > '"+marker+"'\nexec /bin/sleep 30\n")
		start := time.Now()
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"timed out discovering delegated holder", "holder did not exit", "launcher exit", "signal: killed"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("setup error missing %q: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "drainer did not join") {
			t.Fatalf("stalled launcher cleanup lost finiteness: %v", err)
		}
		if userManagerReachable(t) && strings.Contains(err.Error(), "not verified stopped") {
			t.Fatalf("no unit existed; teardown must not report unit failures: %v", err)
		}
		if elapsed >= 5*grace {
			t.Fatalf("stalled launcher cleanup not finite: %s (%v)", elapsed, err)
		}
		data, rerr := os.ReadFile(marker)
		if rerr != nil {
			t.Fatal(rerr)
		}
		assertDescendantGone(t, data)
	})
	t.Run("no_unit_teardown_quiet", func(t *testing.T) {
		// Early launcher failure before any unit could exist must not add
		// unit-teardown noise to the setup diagnostics.
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		launcher := newFakeLauncher(t, "echo 'no-unit sentinel' >&2\nexit 42\n")
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"no-unit sentinel", "exit status 42"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("setup error missing %q: %v", want, err)
			}
		}
		if userManagerReachable(t) && strings.Contains(err.Error(), "not verified stopped") {
			t.Fatalf("no unit existed; teardown must stay quiet: %v", err)
		}
	})
	t.Run("unit_stop_failure_reported", func(t *testing.T) {
		// A unit that verifies as still loaded/active after a failed stop is
		// an explicit teardown failure carrying the observed state and stop
		// evidence, never a silent pass.
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		fakeDir := t.TempDir()
		script := "#!/bin/sh\n" +
			"if [ \"$2\" = stop ]; then echo 'Failed to stop: injected unit failure' >&2\nexit 1\nfi\n" +
			"echo loaded\n" +
			"echo active\n"
		if err := os.WriteFile(filepath.Join(fakeDir, "systemctl"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeDir)
		launcher := newFakeLauncher(t, "echo 'unit-failure sentinel' >&2\nexit 42\n")
		start := time.Now()
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"not verified stopped", "state loaded/active", "injected unit failure", "exit status 42"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("teardown failure missing %q: %v", want, err)
			}
		}
		if elapsed >= 5*grace {
			t.Fatalf("unit-failure reporting not finite: %s (%v)", elapsed, err)
		}
	})
	t.Run("unit_stop_timeout_bounded", func(t *testing.T) {
		// An unresponsive systemctl must be cut at the stop/verify bounds and
		// reported, never waited out.
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		fakeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(fakeDir, "systemctl"), []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeDir)
		launcher := newFakeLauncher(t, "echo 'timeout sentinel' >&2\nexit 42\n")
		start := time.Now()
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"not verified stopped", "did not finish within", "exit status 42"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("bounded teardown failure missing %q: %v", want, err)
			}
		}
		if elapsed >= 5*grace {
			t.Fatalf("unresponsive systemctl teardown not finite: %s (%v)", elapsed, err)
		}
	})
	t.Run("unit_stop_writer_bounded", func(t *testing.T) {
		// A systemctl client that exits while a grandchild inherits its
		// output pipes must not hold the cleanup window open: the stop
		// invocation is force-closed at its output-join bound and the
		// teardown still finishes within the overall budget.
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		fakeDir := t.TempDir()
		marker := filepath.Join(t.TempDir(), "writer-pid")
		script := "#!/bin/sh\n" +
			"if [ \"$2\" = stop ]; then\n" +
			"/bin/sleep 30 &\n" +
			"echo $! > '" + marker + "'\n" +
			"exit 0\n" +
			"fi\n" +
			"echo not-found\n" +
			"echo inactive\n"
		if err := os.WriteFile(filepath.Join(fakeDir, "systemctl"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeDir)
		launcher := newFakeLauncher(t, "echo 'writer sentinel' >&2\nexit 42\n")
		start := time.Now()
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		if strings.Contains(err.Error(), "not verified stopped") {
			t.Fatalf("unit verified gone but reported as teardown failure: %v", err)
		}
		if elapsed >= 5*grace {
			t.Fatalf("inherited writer extended cleanup: %s (%v)", elapsed, err)
		}
		data, rerr := os.ReadFile(marker)
		if rerr != nil {
			t.Fatal(rerr)
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(data)))
		if perr != nil {
			t.Fatal(perr)
		}
		if kerr := syscall.Kill(pid, syscall.SIGKILL); kerr != nil {
			t.Fatal(kerr)
		}
		assertDescendantGone(t, data)
	})
	t.Run("unit_stop_failed_populated_reported", func(t *testing.T) {
		// A failed unit state is not proof of emptiness: when the unit's
		// control group still reports processes, teardown is an explicit
		// failure carrying the observed state, emptiness evidence and
		// stop evidence, never a silent pass on failed.
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		cgRoot := t.TempDir()
		unitCgroup := "/probe.slice/failed-populated.scope"
		if err := os.MkdirAll(filepath.Join(cgRoot, unitCgroup), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cgRoot, unitCgroup, "cgroup.events"), []byte("populated 1\nfrozen 0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		oldRoot := cgroupFSRoot
		cgroupFSRoot = cgRoot
		t.Cleanup(func() { cgroupFSRoot = oldRoot })
		fakeDir := t.TempDir()
		script := "#!/bin/sh\n" +
			"if [ \"$2\" = stop ]; then echo 'Failed to stop: injected unit failure' >&2\nexit 1\nfi\n" +
			"if [ \"$4\" = --property=ControlGroup ]; then echo '" + unitCgroup + "'\nexit 0\nfi\n" +
			"echo loaded\n" +
			"echo failed\n"
		if err := os.WriteFile(filepath.Join(fakeDir, "systemctl"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeDir)
		launcher := newFakeLauncher(t, "echo 'failed-state sentinel' >&2\nexit 42\n")
		start := time.Now()
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		for _, want := range []string{"not verified stopped", "state loaded/failed", "processes not proven empty", "cgroup.events reports processes remain", "injected unit failure", "exit status 42"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("failed-state teardown missing %q: %v", want, err)
			}
		}
		if elapsed >= 5*grace {
			t.Fatalf("failed-state teardown not finite: %s (%v)", elapsed, err)
		}
	})
	t.Run("unit_stop_failed_empty_verified", func(t *testing.T) {
		// Control: a failed unit whose control group the kernel reports
		// empty is gone, so failed state backed by the populated counter
		// does not fail the teardown.
		pointRootViewAt(t, initCgroupNS, nativeMounts)
		cgRoot := t.TempDir()
		unitCgroup := "/probe.slice/failed-empty.scope"
		if err := os.MkdirAll(filepath.Join(cgRoot, unitCgroup), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cgRoot, unitCgroup, "cgroup.events"), []byte("populated 0\nfrozen 0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		oldRoot := cgroupFSRoot
		cgroupFSRoot = cgRoot
		t.Cleanup(func() { cgroupFSRoot = oldRoot })
		fakeDir := t.TempDir()
		script := "#!/bin/sh\n" +
			"if [ \"$2\" = stop ]; then exit 0\nfi\n" +
			"if [ \"$4\" = --property=ControlGroup ]; then echo '" + unitCgroup + "'\nexit 0\nfi\n" +
			"echo loaded\n" +
			"echo failed\n"
		if err := os.WriteFile(filepath.Join(fakeDir, "systemctl"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeDir)
		launcher := newFakeLauncher(t, "echo 'failed-empty sentinel' >&2\nexit 42\n")
		_, err := New(Config{Profile: DefaultProfile(), Concurrency: 1, Grace: grace, SystemdRun: launcher})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		if !strings.Contains(err.Error(), "failed-empty sentinel") {
			t.Fatalf("setup error missing sentinel: %v", err)
		}
		if strings.Contains(err.Error(), "not verified stopped") {
			t.Fatalf("kernel-proven empty failed unit reported as teardown failure: %v", err)
		}
	})
	t.Run("live_backend_close_clean", func(t *testing.T) {
		rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
		unit := rn.Summary().ScopeUnit
		if err := rn.Close(); err != nil {
			t.Fatalf("working backend close regressed: %v", err)
		}
		// A successful watchdog close must leave the real transient unit gone,
		// not just the cgroup directory: the ordinary path keeps its semantics
		// and the unit teardown remains verifiable.
		deadline := time.Now().Add(5 * time.Second)
		for {
			out, err := runUserSystemctl(time.Second, "show", unit, "--property=LoadState", "--property=ActiveState", "--value")
			if err == nil {
				if load, active, _ := strings.Cut(strings.TrimSpace(out), "\n"); unitStoppedStates(load, active) {
					return
				}
				t.Fatalf("scope unit %s survives close: %s", unit, out)
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("scope unit %s state query failed: %v %s", unit, err, out)
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// userManagerReachable reports whether a user service manager answers
// systemctl --user queries, so teardown-quiet assertions only run where the
// unit verification path is actually exercisable.
func userManagerReachable(t *testing.T) bool {
	t.Helper()
	out, err := runUserSystemctl(5*time.Second, "show", fmt.Sprintf("garp-boundedrun-probe-%d.scope", os.Getpid()), "--property=LoadState", "--value")
	return err == nil && strings.TrimSpace(out) != ""
}
func TestRunSetupFailureRefusesBeforeExec(t *testing.T) {
	for _, mode := range []string{"closed", "poisoned", "invalid_leaf", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			evDir := t.TempDir()
			ev, err := OpenEvidence(evDir, false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := ev.Close(); err != nil {
					t.Error(err)
				}
			})
			rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1, Evidence: ev})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "closed":
				if err := rn.Close(); err != nil {
					t.Fatal(err)
				}
			case "poisoned":
				rn.poisoned = true
			case "invalid_leaf":
				rn.cfg.Profile.CPUs = .00001
			case "canceled":
				cancel()
			}
			spec := helperSpec("marker")
			marker := filepath.Join(t.TempDir(), "marker")
			spec.Env = append(spec.Env, "BOUNDED_MARKER="+marker)
			if mode != "invalid_leaf" {
				// A missing binary must not mask the preflight admission error.
				spec.Binary = filepath.Join(t.TempDir(), "missing")
			}
			res, err := rn.Run(ctx, spec)
			if mode != "invalid_leaf" && (res.BinarySHA256 != "" || errors.Is(err, os.ErrNotExist)) {
				t.Fatalf("refused work reached hashing: %+v %v", res, err)
			}
			if res.Launched || err == nil {
				t.Fatalf("%+v %v", res, err)
			}
			if (mode == "closed" || mode == "poisoned") && !errors.Is(err, ErrUnavailable) {
				t.Fatal(err)
			}
			if mode == "canceled" && res.Outcome != OutcomeCanceled {
				t.Fatal(res.Outcome)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("marker exists")
			}
			data, err := os.ReadFile(filepath.Join(evDir, "evidence.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(data), "\n") != 1 || !strings.Contains(string(data), `"launched":false`) || !strings.Contains(string(data), res.BinarySHA256) {
				t.Fatalf("missing refusal evidence: %s", data)
			}
		})
	}
}
func TestRunTerminationFailureIsFinite(t *testing.T) {
	p := DefaultProfile()
	p.WallTime = 100 * time.Millisecond
	rn := requireOrSkipLinuxBackend(t, Config{Profile: p, Concurrency: 1, Grace: 150 * time.Millisecond, KillLeafHook: func(string) error { return errors.New("injected kill failure") }})
	start := time.Now()
	res, err := rn.Run(context.Background(), helperSpec("sleep"))
	if err == nil || res.Outcome != OutcomeTerminationFailed || time.Since(start) >= 1500*time.Millisecond {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = rn.Run(context.Background(), helperSpec("marker"))
	if res.Launched || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("%+v %v", res, err)
	}
}
func TestCloseJoinsActiveCleanup(t *testing.T) {
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 1})
	result := make(chan Result, 1)
	go func() {
		res, err := rn.Run(context.Background(), Spec{Binary: "/bin/sleep", Args: []string{"30"}})
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("active cancellation: %v", err)
		}
		result <- res
	}()
	leaf := filepath.Join(rn.backend.dir, "run-1")
	deadline := time.Now().Add(5 * time.Second)
	for {
		m, _ := readCounters(leaf, "cgroup.events")
		if m["populated"] == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("active execution did not populate leaf")
		}
		time.Sleep(time.Millisecond)
	}
	var queued sync.WaitGroup
	for i := 0; i < 4; i++ {
		queued.Add(1)
		go func() {
			defer queued.Done()
			res, err := rn.Run(context.Background(), Spec{Binary: "/bin/true"})
			if res.Launched || !errors.Is(err, ErrUnavailable) {
				t.Errorf("queued execution: %+v %v", res, err)
			}
		}()
	}
	var closers sync.WaitGroup
	for i := 0; i < 4; i++ {
		closers.Add(1)
		go func() {
			defer closers.Done()
			if err := rn.Close(); err != nil {
				t.Error(err)
			}
		}()
	}
	closers.Wait()
	summary := rn.Summary()
	if summary.PeakMemoryBytes == 0 || summary.PeakTasks == 0 {
		t.Fatalf("aggregate measurements lost: %+v", summary)
	}
	res := <-result
	if !res.Launched || res.Outcome != OutcomeCanceled || res.MemoryPeakBytes == 0 || res.PidsPeak == 0 {
		t.Fatalf("cancellation measurements lost: %+v", res)
	}
	queued.Wait()
	if rn.Summary().Runs != 5 {
		t.Fatal(rn.Summary())
	}
	if _, err := os.Stat(leaf); !os.IsNotExist(err) {
		t.Fatalf("leaf survives Close: %v", err)
	}
}

func TestRunConcurrency(t *testing.T) {
	rn := requireOrSkipLinuxBackend(t, Config{Profile: DefaultProfile(), Concurrency: 3})
	for name, want := range map[string]string{"memory.max": strconv.FormatInt(3*DefaultProfile().MemoryBytes+(32<<20), 10), "memory.swap.max": "0", "pids.max": strconv.Itoa(3*DefaultProfile().MaxTasks + 16)} {
		data, err := os.ReadFile(filepath.Join(rn.backend.dir, name))
		if err != nil || strings.TrimSpace(string(data)) != want {
			t.Fatalf("aggregate %s=%q, want %s: %v", name, data, want, err)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := rn.Run(context.Background(), helperSpec("ok"))
			if err != nil || res.Outcome != OutcomeExited || res.ExitCode != 0 || res.PidsEventsMax != 0 {
				t.Errorf("%+v %v", res, err)
			}
		}()
	}
	wg.Wait()
	if rn.Summary().Runs != 6 || rn.Summary().PeakMemoryBytes == 0 || rn.Summary().PeakTasks == 0 {
		t.Fatal(rn.Summary())
	}
	if err := rn.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rn.backend.dir); !os.IsNotExist(err) {
		t.Fatalf("scope survives Close: %v", err)
	}
}
