package boundedrun

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestFileSHA256(t *testing.T) {
	p := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(p, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	hash, n, err := FileSHA256(p)
	if err != nil || n != 3 || hash != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("digest = %s, %d, %v", hash, n, err)
	}
	if _, _, err := FileSHA256(p + "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
	link := p + "-link"
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if got, size, err := FileSHA256(link); err != nil || got != hash || size != n {
		t.Fatalf("symlink digest = %s, %d, %v", got, size, err)
	}
	paths := []string{filepath.Dir(p)}
	if runtime.GOOS == "linux" {
		fifo := p + "-fifo"
		if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo: %v %s", err, out)
		}
		paths = append(paths, fifo, "/dev/zero")
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			if hash, n, err := FileSHA256(path); err == nil || !strings.Contains(err.Error(), "not a regular file") || hash != "" || n != 0 {
				t.Fatalf("special source = %s, %d, %v", hash, n, err)
			}
		})
	}
}

func TestEvidence(t *testing.T) {
	for _, tt := range []struct {
		name              string
		keep, out, stderr bool
		outcome           Outcome
		retain            bool
	}{
		{name: "normal", outcome: OutcomeExited},
		{name: "keep", keep: true, outcome: OutcomeExited, retain: true},
		{name: "stdout", out: true, outcome: OutcomeOutputLimit, retain: true},
		{name: "stderr", stderr: true, outcome: OutcomeExited, retain: true},
		{name: "memory", outcome: OutcomeMemoryLimit, retain: true},
		{name: "tasks", outcome: OutcomeTasksLimit, retain: true},
		{name: "deadline", outcome: OutcomeDeadlineExceeded, retain: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			ev, err := OpenEvidence(dir, tt.keep)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := ev.Close(); err != nil {
					t.Error(err)
				}
			})
			if _, err := OpenEvidence(dir, false); !errors.Is(err, os.ErrExist) {
				t.Fatalf("reopen = %v", err)
			}
			rec := Record{Label: "query", Binary: "reader", Expected: OutcomeExited, Profile: DefaultProfile(), Result: Result{Outcome: tt.outcome, BinarySHA256: "digest", StdoutTruncated: tt.out, StderrTruncated: tt.stderr}}
			if err := ev.Write(rec, []byte("out"), []byte("err")); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "evidence.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var got Record
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Sequence != 1 || got.Label != rec.Label || got.Outcome != tt.outcome || got.BinarySHA256 != "digest" || got.Expected != OutcomeExited {
				t.Fatalf("record = %+v", got)
			}
			var flat map[string]json.RawMessage
			if err := json.Unmarshal(data, &flat); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"outcome", "binary_sha256", "expected", "profile"} {
				if _, ok := flat[key]; !ok {
					t.Errorf("missing top-level %s", key)
				}
			}
			for _, stream := range []string{"stdout", "stderr"} {
				path := filepath.Join(dir, "run-1."+stream)
				data, err := os.ReadFile(path)
				if tt.retain {
					want := "out"
					if stream == "stderr" {
						want = "err"
					}
					if err != nil || string(data) != want {
						t.Fatalf("stream %s = %q, %v", stream, data, err)
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected output %s: %v", stream, err)
				}
			}
			session := SessionSummary{Profile: DefaultProfile(), ExitCode: 3, Error: "resource limit", ManifestSHA256: map[string]string{"docs": "digest", "code": "other"}}
			if err := ev.WriteSession(session); err != nil {
				t.Fatal(err)
			}
			if err := ev.WriteSession(SessionSummary{}); !errors.Is(err, os.ErrExist) {
				t.Fatalf("session overwrite = %v", err)
			}
			data, err = os.ReadFile(filepath.Join(dir, "session.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), `"manifest_sha256"`) {
				t.Fatalf("session identities missing: %s", data)
			}
			var summary SessionSummary
			if err := json.Unmarshal(data, &summary); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(summary, session) {
				t.Fatalf("session = %+v", summary)
			}
			if err := ev.Close(); err != nil {
				t.Fatal(err)
			}
			if err := ev.Write(rec, nil, nil); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("write after close = %v", err)
			}
			if err := ev.WriteSession(session); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("session after close = %v", err)
			}
		})
	}
}

func TestEvidenceConcurrentSequence(t *testing.T) {
	dir := t.TempDir()
	ev, err := OpenEvidence(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			label := fmt.Sprint(i)
			if err := ev.Write(Record{Sequence: 999, Label: label}, []byte(label), []byte(label)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := ev.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(dir, "evidence.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	count := 0
	for scan.Scan() {
		count++
		var rec Record
		if err := json.Unmarshal(scan.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Sequence != uint64(count) {
			t.Fatalf("sequence = %d, want %d", rec.Sequence, count)
		}
		for _, path := range []string{rec.StdoutFile, rec.StderrFile} {
			data, err := os.ReadFile(filepath.Join(dir, path))
			if err != nil || string(data) != rec.Label {
				t.Fatalf("correlation %s = %q, %v", path, data, err)
			}
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 16 {
		t.Fatalf("records = %d", count)
	}
}

func TestEvidenceOutputRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	ev, err := OpenEvidence(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	path := filepath.Join(dir, "run-1.stdout")
	if err := os.WriteFile(path, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ev.Write(Record{}, nil, nil); !errors.Is(err, os.ErrExist) {
		t.Fatalf("overwrite = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "preserve" {
		t.Fatalf("existing output = %q, %v", data, err)
	}
	// Failed writes consume their sequence; later records cannot alias orphan outputs.
	if err := ev.Write(Record{}, []byte("next"), nil); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(dir, "run-2.stdout"))
	if err != nil || string(data) != "next" {
		t.Fatalf("next output = %q, %v", data, err)
	}
}

// currentUmask reports the process umask read-only (Linux /proc/self/status),
// so permission assertions can be exact without the process-global umask
// mutation that would race with parallel tests.
func currentUmask() (os.FileMode, bool) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "Umask:"); ok {
			m, err := strconv.ParseUint(strings.TrimSpace(v), 8, 32)
			if err != nil {
				return 0, false
			}
			return os.FileMode(m), true
		}
	}
	return 0, false
}

// checkPerm asserts path carries exactly a requested creation mode after the
// process umask. When the umask is unreadable (non-Linux), it asserts only
// that umask never added bits, since umask can only clear them.
func checkPerm(t *testing.T, path string, requested os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	perm := info.Mode().Perm()
	if umask, ok := currentUmask(); ok {
		if want := requested &^ umask; perm != want {
			t.Errorf("%s mode = %o, want %o (requested %o, umask %o)", path, perm, want, requested, umask)
		}
		return
	}
	if perm&^requested != 0 {
		t.Errorf("%s mode = %o exceeds requested %o", path, perm, requested)
	}
}

func TestEvidenceNewDirectoriesPrivate(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "parents", "nested", "evidence")
	ev, err := OpenEvidence(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := ev.Write(Record{Label: "query", Binary: "reader"}, []byte("out"), []byte("err")); err != nil {
		t.Fatal(err)
	}
	if err := ev.WriteSession(SessionSummary{Profile: DefaultProfile(), ExitCode: 2}); err != nil {
		t.Fatal(err)
	}
	if err := ev.Close(); err != nil {
		t.Fatal(err)
	}
	// The leaf directory and every parent OpenEvidence had to create are
	// owner-only; retained stream files and the JSONL/session files stay 0644
	// behind the private directory.
	for _, d := range []string{filepath.Join(base, "parents"), filepath.Join(base, "parents", "nested"), dir} {
		checkPerm(t, d, 0700)
	}
	for _, f := range []string{"evidence.jsonl", "run-1.stdout", "run-1.stderr", "session.json"} {
		checkPerm(t, filepath.Join(dir, f), 0644)
	}
	if _, err := OpenEvidence(dir, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("reopen = %v", err)
	}
}

func TestEvidenceExistingDirectoryPermissionsPreserved(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "evidence")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	ev, err := OpenEvidence(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := ev.Write(Record{Label: "query", Binary: "reader"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := ev.Close(); err != nil {
		t.Fatal(err)
	}
	// A caller-owned directory keeps its own permissions; OpenEvidence only
	// governs directories it creates itself.
	checkPerm(t, dir, 0755)
	checkPerm(t, filepath.Join(dir, "evidence.jsonl"), 0644)
	if _, err := OpenEvidence(dir, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("reopen = %v", err)
	}
}
