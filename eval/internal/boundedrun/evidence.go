package boundedrun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Record is the common per-execution JSONL contract. Result is flattened so
// outcome and binary_sha256 remain top-level fields. Environment values are
// deliberately not persisted. Args and paths may identify inputs: OpenEvidence
// creates new evidence directories owner-only, but callers passing a
// pre-existing directory remain responsible for its privacy when handling
// sensitive data. Sequence and stream filenames are owned by Evidence, not the
// runner's leaf counter: concurrent runs are numbered in Write order, starting
// at 1. LeafCgroup separately identifies the execution boundary. Failed writes
// consume a sequence.
type Record struct {
	Sequence uint64   `json:"sequence"`
	Label    string   `json:"label"`
	Source   string   `json:"source"`
	Binary   string   `json:"binary"`
	Args     []string `json:"args"`
	Dir      string   `json:"dir,omitempty"`
	Expected Outcome  `json:"expected"`
	Profile  Profile  `json:"profile"`
	Result
	Error      string `json:"error,omitempty"`
	StdoutFile string `json:"stdout_file,omitempty"`
	StderrFile string `json:"stderr_file,omitempty"`
}

// SessionSummary is written even on pre-execution refusal. Callers provide the
// resolved profile, final harness exit code (not a child's exit), checked cleanup
// error, and aggregate runner measurements when available. Empty backend/scope
// and zero runs are valid for setup refusal. No duplicate per-run schema is used.
// ManifestSHA256 is optional: when present it holds the manifest identities of
// corpora whose verification completed successfully. It is omitted by callers
// without manifests and never asserts a loaded-but-unverified corpus.
type SessionSummary struct {
	Profile         Profile           `json:"profile"`
	Concurrency     int               `json:"concurrency"`
	Backend         string            `json:"backend"`
	ScopeUnit       string            `json:"scope_unit"`
	Runs            int               `json:"runs"`
	PeakMemoryBytes uint64            `json:"peak_memory_bytes"`
	PeakTasks       uint64            `json:"peak_tasks"`
	ManifestSHA256  map[string]string `json:"manifest_sha256,omitempty"`
	ExitCode        int               `json:"exit_code"`
	Error           string            `json:"error,omitempty"`
}

// FileSHA256 hashes regular, unchanged local files (including symlink targets).
// Preflight filesystem I/O is outside execution deadlines and is not cancelable.
func FileSHA256(path string) (string, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%s: provenance source is not a regular file", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|provenanceOpenFlags, 0)
	if err != nil {
		return "", 0, err
	}
	// Recheck the opened descriptor before reading. On Linux, O_NONBLOCK
	// prevents a replacement FIFO from blocking open between Stat and OpenFile.
	info, err = f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: provenance source is not a regular file", path)
	}
	if err != nil {
		return "", 0, errors.Join(err, f.Close())
	}
	h := sha256.New()
	n, readErr := io.Copy(h, f)
	if err := errors.Join(readErr, f.Close()); err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// Evidence serializes durable appends and owns unique output filenames. Callers
// must check every write and Close error; persistence failure is not a valid run.
// A failed JSONL write poisons further appends to avoid appending to a partial line.
type Evidence struct {
	mu         sync.Mutex
	dir        string
	keepOutput bool
	file       *os.File
	sequence   uint64
	appendErr  error
	closed     bool
	closeErr   error
}

// OpenEvidence creates a missing evidence directory -- including every parent
// it has to create -- with owner-only permissions (0700, subject to the
// process umask), because evidence records argv, paths and retained output.
// A directory that already exists keeps its own permissions: callers passing
// a pre-existing directory remain responsible for its privacy. The JSONL and
// session files are written 0644 inside the directory and are never
// overwritten (O_EXCL); reopening an evidence directory fails.
func OpenEvidence(dir string, keepOutput bool) (*Evidence, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "evidence.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}
	return &Evidence{dir: dir, keepOutput: keepOutput, file: f}, nil
}

// Write retains already-capped stream bytes when requested, truncated, or limited.
// Both files are synced before the JSONL line that refers to them. Neither stream
// files nor evidence.jsonl are ever overwritten. Output failures may leave orphan
// files, but never a successful JSONL record referring to missing output files.
func (e *Evidence) Write(rec Record, stdout, stderr []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return os.ErrClosed
	}
	if e.appendErr != nil {
		return e.appendErr
	}
	e.sequence++
	rec.Sequence = e.sequence
	rec.StdoutFile, rec.StderrFile = "", ""
	retain := e.keepOutput || rec.StdoutTruncated || rec.StderrTruncated || rec.Outcome.IsResourceLimit()
	if retain {
		rec.StdoutFile = fmt.Sprintf("run-%d.stdout", rec.Sequence)
		rec.StderrFile = fmt.Sprintf("run-%d.stderr", rec.Sequence)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if retain {
		if err := writeExclusive(filepath.Join(e.dir, rec.StdoutFile), stdout); err != nil {
			return err
		}
		if err := writeExclusive(filepath.Join(e.dir, rec.StderrFile), stderr); err != nil {
			return err
		}
	}
	if _, err := e.file.Write(append(data, '\n')); err != nil {
		e.appendErr = err
		return err
	}
	if err := e.file.Sync(); err != nil {
		e.appendErr = err
		return err
	}
	return nil
}

// WriteSession is exclusive, not replaceable. On failure an incomplete file may
// remain as evidence of persistence failure; callers must report the error.
func (e *Evidence) WriteSession(summary SessionSummary) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return os.ErrClosed
	}
	data, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	return writeExclusive(filepath.Join(e.dir, "session.json"), append(data, '\n'))
}

func writeExclusive(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	return errors.Join(writeErr, syncErr, f.Close())
}

// Close is idempotent and serialized with writes; repeated calls preserve errors.
func (e *Evidence) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.closed {
		e.closed = true
		e.closeErr = errors.Join(e.appendErr, e.file.Sync(), e.file.Close())
	}
	return e.closeErr
}
