---
name: garp-perf-benchmarking
description: "Use when measuring garp prefilter perf caps. Harness."
---

# garp prefilter performance benchmarking

## When to Use
A garp card has a before/after perf cap (Stage 1 discovery, prefilters, cleaner readers),
or two agents report conflicting percentages for the same change.

## Harness (scratch only, never in the repo)
Build the current runner with `make boundedrun`. Historical garp baselines,
untrusted/adversarial corpora and external reference readers MUST execute via
`bin/boundedrun`, never raw `Popen`/`exec.Command` drivers or an old unbounded
eval harness. See `eval/README.md` for Linux cgroup v2 runtime prerequisites,
finite profiles, batch JSONL and the synthetic-isolation gate before historical
hostile controls. Unsupported/non-delegated hosts fail closed; do not change
gateway/host configuration or substitute an unbounded fallback.

Pass identical explicit `-limit-memory-mib`, `-limit-tasks`, `-limit-cpus`,
`-limit-wall`, `-limit-stdout-kib` and `-limit-stderr-kib` across compared variants.
Use `-fixture` for input hashes, `-source` for provenance, fresh `-evidence`
directories and explicit `-expect` outcomes for negative controls. An expected
resource failure is not product success; unexpected breaches stop the batch
with exit 3, cancel in-flight work, and never retry or raise limits. An external
dispatcher's retry policy cannot authorize bypassing this rule. Check cleanup,
process status, session JSON and retained streams, not just outcome names.
Copy receipts/raw evidence to durable storage before scratch expires.
Pin `skills: ["garp-perf-benchmarking"]` on operational verification and SQA
cards (including `gh-106-E` and `gh-106-SQA`) per `AGENTS.md`.

1. `git archive <sha> | tar -x -C $TMPDIR/<dir>/<variant>` per variant; never `git worktree` (touches .git).
2. Probe = `cmd/<probe>/main.go` inside each tree (module `garp`), calling
   `search.FindFilesWithFirstWordProgressPartial(terms, {txt,md,html,docx}, workers, nil, root, nil, mode)`.
   Per rep: re-read every corpus file (warm), `runtime.GC()`, time one scan.
3. Interleave variants, alternate order per round, report medians of >= 9 samples + min/max.
4. Corpora: codie's 41 MB prose (600 x 68.3 KB) and 113 MB split-dense recipe (comment on gh-45-A),
   PLUS a small-file corpus (20k x 2 KB) and a 4-worker row. Large-file-only corpora hide per-file costs.
5. Fuzz soundness with an oracle `matcher.matches(cleanSearchContent(raw))` vs Stage 1 admission on a temp
   file; include a mutation negative control.

## Pitfalls
- Keep coordinator command receipts, retrieval results and runner evidence in
  separate directories. Create receipts exclusively and reject path collisions;
  test with a sentinel result before long runs so logging cannot overwrite scores.
- The 512 MiB/zero-swap/32-task/1-CPU/30s/8-MiB-stdout/1-MiB-stderr profile is
  an initial proposed engineering default, not a measured acceptance result.
  `cpu.max` throttles multi-worker scans: select a finite `-limit-cpus` matching
  `-workers` equally for both variants before running. Never raise it on failure.
  Batch concurrency (1..64) bounds aggregate memory to N*memory+32 MiB and tasks
  to N*tasks+16; it does not make per-leaf CPU caps aggregate caps.
- Record host/environment and containment setup/cleanup overhead separately from
  product search timings. Runner elapsed time includes containment work; do not
  claim pure search performance from whole-run wall time or compare unlike profiles.
- discovery calls `FADV_DONTNEED` after every file (`search/file_advice_unix.go`): repeated scans without
  re-warming read from disk (~2.5x slower), shrinking CPU-regression percentages. State which regime.
- Per-file heap allocations (e.g. a reader with an inline `[64*1024]byte`) explode on small-file trees
  and with >1 worker (GC); 68 KB corpora barely show them.
- `asciiPlainTermIndexCI` in Contains/Prefix mode has no boundary short-circuit: a Contains scan is slower
  than an Off scan unless a first-byte filter is added.
- `cp -r src dst` into an existing `dst` nests the copy; copy files explicitly.
- In kanban workers, `terminal(background=true)` runs zsh without the snap `go` on PATH; run go
  commands in the foreground (<= 600 s) and only background pure-binary loops.
- `rm -rf` / `find -delete` are blocked unattended: delete files by glob, `rmdir` dirs, leave trees for prune.
