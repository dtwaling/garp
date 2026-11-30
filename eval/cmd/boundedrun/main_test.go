package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"garp/eval/internal/boundedrun"
)

const fixtureHash = "be982debb3be6ab85fddd67db3e31fa9d8c765fd740db31d9fe25dc1d983333c"

func TestXRefFixturePinned(t *testing.T) {
	h, n, e := boundedrun.FileSHA256("../../testdata/adversarial/xref_index_oob.pdf")
	if e != nil || n != 609 || h != fixtureHash {
		t.Fatalf("fixture: %s %d %v", h, n, e)
	}
}

func TestCLIHelper(t *testing.T) {
	if os.Getenv("BOUNDED_CLI_HELPER") != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	switch args[0] {
	case "allocate":
		b := make([]byte, 32<<20)
		for i := range b {
			b[i] = 1
		}
		time.Sleep(time.Second)
		runtime.KeepAlive(b)
	case "marker":
		if err := os.WriteFile(args[1], []byte("launched"), 0600); err != nil {
			os.Exit(9)
		}
	case "sleep":
		time.Sleep(10 * time.Second)
	}
	os.Exit(0)
}
func helper(t *testing.T, mode string, more ...string) []string {
	t.Helper()
	t.Setenv("BOUNDED_CLI_HELPER", "1")
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	return append([]string{exe, "-test.run=^TestCLIHelper$", "--", mode}, more...)
}
func session(t *testing.T, dir string, code int) {
	t.Helper()
	b, e := os.ReadFile(filepath.Join(dir, "session.json"))
	if e != nil {
		t.Fatal(e)
	}
	var s boundedrun.SessionSummary
	if e = json.Unmarshal(b, &s); e != nil || s.ExitCode != code {
		t.Fatalf("session: %s %v", b, e)
	}

}
func records(t *testing.T, dir string) []boundedrun.Record {
	t.Helper()
	b, e := os.ReadFile(filepath.Join(dir, "evidence.jsonl"))
	if e != nil {
		t.Fatal(e)
	}
	var out []boundedrun.Record
	for _, line := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var r boundedrun.Record
		if e = json.Unmarshal(line, &r); e != nil {
			t.Fatal(e)
		}
		out = append(out, r)
	}
	return out
}
func requireBackend(t *testing.T) {
	t.Helper()
	r, e := boundedrun.New(boundedrun.Config{Profile: boundedrun.DefaultProfile(), Concurrency: 1})
	if e != nil {
		if os.Getenv("GARP_REQUIRE_BOUNDEDRUN") == "1" {
			t.Fatal(e)
		}
		t.Skipf("bounded backend unavailable: %v", e)
	}
	if e = r.Close(); e != nil {
		t.Fatal(e)
	}
}
func TestUnavailableRefusesBeforeExec(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	var stderr bytes.Buffer
	args := append([]string{"-evidence", dir, "-systemd-run", "/nonexistent/systemd-run", "--"}, helper(t, "marker", marker)...)
	if code := run(args, &stderr); code != 2 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	if _, e := os.Stat(marker); !os.IsNotExist(e) {
		t.Fatalf("marker: %v", e)
	}
	session(t, dir, 2)
}
func TestCandidateRejectsXRefFixtureNormally(t *testing.T) {
	requireBackend(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "garp")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = "../../.."
	cmd.Env = append(os.Environ(), "GOPROXY=off", "CGO_ENABLED=0")
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("build: %v %s", e, b)
	}
	fixture, e := filepath.Abs("../../testdata/adversarial/xref_index_oob.pdf")
	if e != nil {
		t.Fatal(e)
	}
	ev := filepath.Join(dir, "ev")
	var stderr bytes.Buffer
	code := run([]string{"-evidence", ev, "-fixture", fixture, "-source", "candidate", "--", bin, "zxlzwqprobexrefp", "--json", "--startdir", filepath.Dir(fixture), "--no-ignore", "--file-timeout-binary", "60000"}, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	session(t, ev, 0)
	rs := records(t, ev)
	if len(rs) != 1 {
		t.Fatal(rs)
	}
	r := rs[0]
	if r.Outcome != boundedrun.OutcomeExited || r.ExitCode != 0 || len(r.BinarySHA256) != 64 || r.MemoryPeakBytes >= 64<<20 || len(r.InputDigests) != 1 || r.InputDigests[0].SHA256 != fixtureHash {
		t.Fatalf("record: %+v", r)
	}
	b, e := os.ReadFile(filepath.Join(ev, r.StdoutFile))
	if e != nil {
		t.Fatal(e)
	}
	var result struct {
		Matches int
		Results []json.RawMessage
	}
	if e = json.Unmarshal(b, &result); e != nil || result.Matches != 0 || len(result.Results) != 0 {
		t.Fatalf("unexpected search result: %s %v", b, e)
	}
}
func TestNegativeControlVisible(t *testing.T) {
	requireBackend(t)
	for _, tc := range []struct {
		mode, expect string
		code         int
	}{{"allocate", "memory_limit", 0}, {"exit", "memory_limit", 1}, {"allocate", "output_limit", 3}, {"exit", "exited", 0}} {
		t.Run(tc.mode+tc.expect, func(t *testing.T) {
			dir := t.TempDir()
			var stderr bytes.Buffer
			args := append([]string{"-evidence", dir, "-limit-memory-mib", "16", "-expect", tc.expect, "--"}, helper(t, tc.mode)...)
			if code := run(args, &stderr); code != tc.code {
				t.Fatalf("exit %d: %s", code, &stderr)
			}
			session(t, dir, tc.code)
			rs := records(t, dir)
			if len(rs) != 1 || string(rs[0].Expected) != tc.expect {
				t.Fatal(rs)
			}
			if tc.mode == "allocate" && tc.code == 0 {
				if !strings.Contains(stderr.String(), "NEGATIVE CONTROL: expected memory_limit, got memory_limit -- not a product success") || rs[0].Outcome != boundedrun.OutcomeMemoryLimit {
					t.Fatalf("%s %+v", &stderr, rs)
				}
			} else if strings.Contains(stderr.String(), "NEGATIVE CONTROL") {
				t.Fatal(&stderr)
			}
		})
	}
}
func TestBatchStopsOnUnexpectedLimit(t *testing.T) {
	requireBackend(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	entries := []map[string]any{{"argv": helper(t, "allocate"), "expect": "exited"}, {"argv": helper(t, "marker", marker)}}
	var batch bytes.Buffer
	for _, v := range entries {
		if e := json.NewEncoder(&batch).Encode(v); e != nil {
			t.Fatal(e)
		}
	}
	path := filepath.Join(dir, "batch.jsonl")
	if e := os.WriteFile(path, batch.Bytes(), 0600); e != nil {
		t.Fatal(e)
	}
	ev := filepath.Join(dir, "ev")
	var stderr bytes.Buffer
	if code := run([]string{"-evidence", ev, "-batch", path, "-limit-memory-mib", "16"}, &stderr); code != 3 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	if _, e := os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	session(t, ev, 3)
	if rs := records(t, ev); len(rs) != 1 || rs[0].Outcome != boundedrun.OutcomeMemoryLimit {
		t.Fatal(rs)
	}
}
func TestBatchRefusesSpecialProvenance(t *testing.T) {
	requireBackend(t)
	for _, binary := range []bool{false, true} {
		t.Run(fmt.Sprintf("binary=%t", binary), func(t *testing.T) {
			dir := t.TempDir()
			fifo := filepath.Join(dir, "fifo")
			if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
				t.Fatalf("mkfifo: %v %s", err, out)
			}
			marker := filepath.Join(dir, "marker")
			var batch bytes.Buffer
			// Both concurrent workers must refuse before launching, and join so
			// the final session survives sibling cancellation. The third is queued.
			for _, source := range []string{fifo, "/dev/zero"} {
				argv := helper(t, "marker", marker)
				fixtures := []string{source}
				if binary {
					argv, fixtures = []string{source}, nil
				}
				if err := json.NewEncoder(&batch).Encode(map[string]any{"argv": argv, "fixtures": fixtures}); err != nil {
					t.Fatal(err)
				}
			}
			if err := json.NewEncoder(&batch).Encode(map[string]any{"argv": helper(t, "marker", marker)}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "batch.jsonl")
			if err := os.WriteFile(path, batch.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			ev := filepath.Join(dir, "ev")
			var stderr bytes.Buffer
			if code := run([]string{"-evidence", ev, "-batch", path, "-concurrency", "2"}, &stderr); code != 2 {
				t.Fatalf("exit %d: %s", code, &stderr)
			}
			session(t, ev, 2)
			rs := records(t, ev)
			if len(rs) < 1 || len(rs) > 2 || !strings.Contains(stderr.String(), "not a regular file") {
				t.Fatalf("refusal records: %+v %s", rs, &stderr)
			}
			for _, r := range rs {
				if r.Launched || r.LeafCgroup != "" {
					t.Fatalf("launched: %+v", r)
				}
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("marker: %v", err)
			}
		})
	}
}

func TestEvidenceDirectoryPermissions(t *testing.T) {
	// dirPermPrivate asserts a newly created evidence directory grants no
	// group or other access, which holds under any umask because OpenEvidence
	// requests owner-only permission bits.
	dirPermPrivate := func(t *testing.T, dir string) {
		t.Helper()
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm&0077 != 0 {
			t.Errorf("evidence directory %s mode = %o, want owner-only", dir, perm)
		}
	}
	refuse := []string{"-systemd-run", "/nonexistent/systemd-run", "--", "dummy"}
	t.Run("default-under-tmpdir", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		var stderr bytes.Buffer
		if code := run(refuse, &stderr); code != 2 {
			t.Fatalf("exit %d: %s", code, &stderr)
		}
		matches, err := filepath.Glob(filepath.Join(tmp, "garp-boundedrun-*"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("default evidence directories = %v, %v", matches, err)
		}
		dirPermPrivate(t, matches[0])
		session(t, matches[0], 2)
	})
	t.Run("explicit-new-path", func(t *testing.T) {
		dir := t.TempDir()
		ev := filepath.Join(dir, "ev")
		var stderr bytes.Buffer
		if code := run(append([]string{"-evidence", ev}, refuse...), &stderr); code != 2 {
			t.Fatalf("exit %d: %s", code, &stderr)
		}
		dirPermPrivate(t, ev)
		session(t, ev, 2)
	})
	t.Run("explicit-existing-directory", func(t *testing.T) {
		dir := t.TempDir()
		ev := filepath.Join(dir, "ev")
		if err := os.Mkdir(ev, 0755); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(ev)
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		if code := run(append([]string{"-evidence", ev}, refuse...), &stderr); code != 2 {
			t.Fatalf("exit %d: %s", code, &stderr)
		}
		after, err := os.Stat(ev)
		if err != nil {
			t.Fatal(err)
		}
		if after.Mode().Perm() != before.Mode().Perm() {
			t.Errorf("existing evidence directory mode = %o, want unchanged %o", after.Mode().Perm(), before.Mode().Perm())
		}
		session(t, ev, 2)
	})
}

func TestInvalidCLI(t *testing.T) {
	for i, args := range [][]string{{}, {"-expect", "bogus", "--", "dummy"}, {"-batch", "missing", "--", "dummy"}, {"-concurrency", "0", "--", "dummy"}} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			var stderr bytes.Buffer
			args = append([]string{"-evidence", t.TempDir()}, args...)
			if c := run(args, &stderr); c != 2 {
				t.Fatalf("exit %d: %s", c, &stderr)
			}
		})
	}
}
