# AGENTS.md

Orientation for agents working on **machin** (the toolchain) / **MFL** (the
language). Humans state intent; the machine reads and writes the code.

> **Start here: run `machin guide`.** It leads with a DOMAINS map (web / gamedev / backend) and embeds the domain how-tos — `machin guide --skill web` or `--skill gamedev` prints the full skill offline, so you never need to reverse-engineer a demo repo to learn a domain.
>
> **Learn the language:** It emits the
> complete, version-exact feature surface — keywords, every builtin with its
> signature, idioms, and gotchas — as JSON (default) or `--text` (prose), from
> the compiler's own source-of-truth catalog (so it never drifts). This file is
> about *contributing to the toolchain*; `machin guide` is about *writing MFL*.

> **First, make sure your `machin` is current.** The guide catalog is compiled
> *into* the binary, so a stale binary advertises a stale feature set — an agent
> running an old `machin` won't see recently added builtins and may wrongly
> conclude a capability is missing (this is what produced #196: `http_get`/`parse`
> already existed, but an out-of-date binary didn't surface them). `make install`
> copies the build to `$PREFIX/bin`, but nothing rebuilds it after a `git pull`,
> so the `machin` on your `PATH` can silently lag the source. Before relying on
> the language surface, rebuild and verify the versions agree:
>
> ```sh
> make install      # or: go build -o "$(command -v machin)" .
> test "$(machin guide | sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' | head -1)" \
>      = "$(sed -n 's/.*machinVersion = "\([^"]*\)".*/\1/p' guide.go)" \
>      && echo "machin is current" || echo "STALE: rebuild/install machin"
> ```
>
> (Also delete any stray `./machin` build artifact in the repo — it is gitignored
> and easy to run by accident.)

## Current direction: dogfood

The POC goal is met; machin is now grown by **building real things** and letting
real use surface the gaps, which then get filled in the language. Recent
examples: a concurrent HTTP health checker added `dial`/`now_ms`/`parse_int`; a
static-site generator added native file I/O (`read_file`/`write_file`/`list_dir`/
`mkdir`) and a parser fix. **When you ship a real app/tool built with machin,
add it to [awesome-machin](https://github.com/javimosch/awesome-machin)** (the
curated ecosystem list). Each app is its own public repo under `javimosch` with
a `build.sh` (`machin encode src/*.src > app.mfl && machin build app.mfl`).

> **When you discover an MFL gotcha, a new pattern, or an FFI caveat during
> dogfooding, record it in [machin-learn](https://github.com/javimosch/machin-learn)**
> — the agent knowledge base for MFL, seven skill files under `.agents/skills/`
> covering language, builtins, gotchas, FFI, terminal/TUI, networking, and
> storage/SQLite. Each skill is a self-contained `.md` an agent loads in one
> `read` call. Keeping machin-learn current means the next agent won't hit the
> same wall twice. (If the learning is specific to a domain — web, game-dev,
> backend — it also belongs in `skills/machin-*/SKILL.md` in this repo; the
> general MFL gotchas go in machin-learn.)

Building a **web app** (HTTP server, JSON API, SSR, a reactive wasm UI, or a
CRUD back-office)? Read [`skills/machin-web/SKILL.md`](skills/machin-web/SKILL.md)
first — the machweb/reactive/router frameworks, the wasm bridge + host↔wasm
marshaling, the SQLite data layer (`parse(rows, []T{})` to decode rows), build-and-
verify, and the gotchas. A runnable data-layer reference is
[`examples/complex/sqlite_crud.mfl`](examples/complex/sqlite_crud.mfl); direction
and gap roadmap live in [`docs/NORTH-STAR-WEB.md`](docs/NORTH-STAR-WEB.md).

Building an **SME backend** (a datastore client, auth, a service integration)? The
direction and capability/gap matrix live in
[`docs/NORTH-STAR-BACKEND.md`](docs/NORTH-STAR-BACKEND.md). machin already has embedded
SQLite and a pure-MFL **PostgreSQL** client ([`framework/postgres.src`](framework/postgres.src)
— wire protocol + SCRAM-SHA-256, no libpq); both return rows as JSON that
`parse(rows, []T{})` decodes.

Building a **game** (terminal TUI or raylib GUI/audio)? Read
[`skills/machin-gamedev/SKILL.md`](skills/machin-gamedev/SKILL.md) first — the
canonical setup, build-and-verify workflow, raylib FFI surface, and accumulated
caveats/gotchas (especially MFL's no-implicit-`int`→`float` rule), distilled from
the game/demo series. Game-dev has become a primary dogfood domain; its direction
and gap roadmap live in [`docs/NORTH-STAR-GAMEDEV.md`](docs/NORTH-STAR-GAMEDEV.md).

## What this is

machin compiles MFL to native code through C:

```
.mfl (canonical text) ──▶ parse ──▶ infer types ──▶ emit C ──▶ cc -O2 ──▶ native binary
```

| Stage | File |
|-------|------|
| Lex / parse | `lexer.go`, `parser.go` |
| Lambda-lift / closure-convert | `transform.go` |
| Type inference + monomorphization | `types.go` |
| C codegen | `codegen.go` |
| Build / run (invokes `cc`) | `build.go` |
| CLI | `main.go` |

The full language reference is [`SPEC.md`](SPEC.md).

## Standing constraints (do not violate)

- **The `.mfl` source of truth is canonical plain text.** One normalized
  function (or type) per line, a blank line between declarations. It is
  greppable, diffable, and editable in place — keep it that way. Machine-first
  means the language is *shaped for machine authoring* (terse, no type
  annotations, canonical one-line form, function-addressable), not that it is
  encoded. A dense base64 "packed" form exists via `machin pack` for
  distribution only; `machin run` reads either form, but the committed source is
  text. (This replaced a base64-as-source design: measured with `tools/tokcost.py`,
  base64 costs an agent ~2.5× the output tokens to write/edit — it taxed the very
  machine-speed it was meant to signal. See PRs/issue history.)
- **Machine-first / minimalism.** Prefer the smallest change that holds the
  surface minimal. The north star is *low agent write/edit cost* (output tokens)
  — measure form/syntax changes with `tools/tokcost.py` and `tools/tokmin.py`,
  don't guess. Before claiming a syntax change is reliability-neutral, run it
  through `tools/reliability/` too — tokens saved mean nothing if the change
  makes a model write the code wrong more often; real cost is tokens × tries.
  (Lesson already paid for: tokens are saved by removing what the
  tokenizer *charges* for — whitespace, ~13% — not by shortening keywords it
  already packs into one token; `func`→`fn` saves 0, `println`→`pln` is worse.)
  The canonical `.mfl` form is whitespace-tightened; keep emitted/committed code
  in it (`tighten` in `main.go`, guarded by `TestExamplesAreCanonical`). Target
  C/Rust/Zig-class performance — the default build has no runtime overhead a C
  programmer wouldn't accept.
- Keep the working tree clean. Commit/push only the intended change.

## Dev workflow

```bash
go build ./...                 # build the compiler
go vet ./... && go test ./...  # must be green before a PR
make examples                  # run every example (also: examples/run.sh)
```

**Anything a person waits on takes at most 5 minutes** (PR checks, push-to-main
checks, the tag release). Slower work runs once a day.

| workflow | when | what |
|---|---|---|
| `ci.yml` | every PR, every push to `main` | `test (1/4..4/4)`: the whole Go suite (not `-short`) sharded by `tools/ci-shard.sh`. `checks`: build, vet, MFL suites + MFL coverage floor, prelude-diff, examples, ASan, selfhost oracle + fixpoint, version check (`main` only). `cross`: wasm/windows smoke builds. `windows-run`: runs the exes on Windows. Informational (not in `gate`): `test (macos suite)` — the same Go suite on macOS arm64 — plus `macos` (hello-world + core tests) and `macos-mfl` (MFL suites + OpenSSL link smoke). `gate`: **the required check**, green only if all of the gated jobs are |
| `nightly.yml` | daily, and `gh workflow run nightly.yml` | the whole suite unsharded, then the `DAILY_ONLY` tests (today: the Go coverage floor, `TestTypesCoverageFloor`) |

- New tests are picked up by a shard automatically. All tests must live in the
  root package (`tools/ci-shard.sh check` fails otherwise).
- The jobs carry `timeout-minutes`. When a shard nears it, first make the slow
  test faster; then add a shard (the matrix, `name`, `run` and `check` counts in
  `ci.yml`). Moving a test to `DAILY_ONLY` in `tools/ci-shard.sh` is the last
  resort: a PR can then break it unnoticed for up to 24h.
- Do **not** tag a slow test `testing.Short()` to dodge the time budget: the
  coverage floor's reentry runs `go test -short`, so a self-tag also removes the
  test's covered statements from the floor's measurement (a tag-based attempt
  sank it 0.10pp under 87%).
- The Go coverage floor no longer runs on PRs. After removing or weakening
  tests, check it with a nightly run on your branch:
  `gh workflow run nightly.yml --ref <branch>` (branch runs never touch the
  tracking issue or block releases).
- A red nightly on `main` opens or updates the issue "nightly CI is failing" and
  **blocks releases**; the next green run closes it. GitHub disables schedules
  after 60 days without repository activity (`gh workflow enable nightly.yml`).
- The shared toolchain setup (zig, locales, C libs) is
  `.github/actions/test-env`, used by both workflows, so they cannot drift.

Author MFL by writing loose Go-like `.src` text and minting `.mfl` from it:

```bash
go run . encode my.src > my.mfl      # multiple files concatenate (framework + app)
go run . run my.mfl                  # compile to native + execute
go run . run my.mfl --safe           # + bounds / div-zero / overflow checks
```

When adding a language feature, thread it through **every** pass that switches on
node type: `transform.go` (lifter, `collectDeclared`, `freeIdents`), `types.go`
(`genStmt`, and arity/return walkers), and `codegen.go`. Add a test in
`*_test.go` and, when it is user-facing, an example under `examples/complex/`
and a note in `SPEC.md`, `README.md`, and `docs/LANGUAGE.md`, plus the relevant
idiom/gotcha in the `machin guide` catalog (`guide.go`).

### Touching codegen? Port it to `selfhost/` too

**There are two compilers**, and CI now requires them to emit the *same C*. A
change to `codegen.go` that is not mirrored in `selfhost/` turns the build red:

| gate | what it checks | fix when it fails |
|---|---|---|
| prelude regenerated | `selfhost/cgprelude.src` matches the Go C runtime | `python3 selfhost/gen-prelude.py` and commit the result |
| codegen oracle | `selfhost/verify-cgen.sh` — 415 programs, byte-diffed against the Go compiler | port the emit change into `selfhost/cg*.src` |
| fixpoint | `selfhost/verify-fixpoint.sh` — the compiler still reproduces itself, and matches the reference | usually falls out of fixing the two above |

This is not bureaucracy. Before these gates existed, **six** codegen changes had
silently failed to land in the self-hosted compiler, and four of them were
correctness bugs in self-hosted builds — `strlen(NULL)`, lost `&&`
short-circuiting, JSON fields dropped after a `null`, always-copying `append`
(#625, #626). The two compilers had been building observably different programs
for an unknown number of commits, and the README's "compiles itself" badge was
asserting something nothing checked.

Changing the **C runtime** (any `*Runtime` string in `codegen.go`) means
regenerating the prelude; changing an **emitter** means editing the matching
`selfhost/cg*.src`. Run all three locally before pushing — together they take
about 30 seconds.

> **`gen-prelude.py` builds the prelude with `./bin/machin` by default** — not
> the compiler you just changed. If that binary is stale, the regen produces an
> *identical file*: no diff, no error, and your runtime change silently never
> reaches the self-hosted compiler. Always pass the freshly built one:
> `MACHIN=/tmp/machin-new python3 selfhost/gen-prelude.py` (or `go build -o
> bin/machin .` first). Symptom you got it wrong: `git status` shows
> `cgprelude.src` unmodified right after a runtime edit.

### Branch → PR → merge

Feature work goes on a branch, then a PR, then squash-merge + delete the branch.
- Commit messages end with:
  `Co-Authored-By: Claude Opus 4.8 (1M context) <noreply@anthropic.com>`
- PR bodies end with:
  `🤖 Generated with [Claude Code](https://claude.com/claude-code)`
- Do not merge without the user's go-ahead.
- Stacked PRs: GitHub *closes* (does not retarget) a PR when its base branch is
  deleted on merge. If you stack, expect to rebase the child onto `main`
  (`git rebase origin/main` — already-merged commits drop out as duplicate
  patches) and open a fresh PR against `main`.
- `selfhost/cgprelude.src` is generated and **will conflict on rebase** whenever
  main touched the runtime underneath you. Take upstream's copy
  (`git checkout origin/main -- selfhost/cgprelude.src`), regenerate with the
  freshly built compiler (`MACHIN=... python3 selfhost/gen-prelude.py`), `git
  add` it, `git rebase --continue`. Never hand-merge base64 blocks.

## Releasing

Releases are automated by [`.github/workflows/release.yml`](.github/workflows/release.yml).
Pushing a `v*` tag cross-compiles machin and attaches the binaries to that tag's
GitHub release.

> **`main` is a protected branch.** You cannot commit a release directly to it —
> `git push origin main` is rejected by the branch hook. Releases go through a PR
> like everything else, and the tag is applied to the **squashed commit on `main`**
> afterwards.
>
> **A tag push is still not a protected operation** — `git push origin vX.Y.Z`
> succeeds even when a push to `main` was just rejected — but since v0.127.0 the
> release workflow **refuses to build an unverified tag**. Before compiling
> anything it checks that:
>
> 1. the tagged commit is contained in `origin/main`, and
> 2. the `ci` run for that exact commit concluded `success`.
>
> It then checks that the latest completed (not cancelled) `nightly` run on
> `main` is not red. No run yet, or one older than 48h, only warns.
>
> The release workflow **runs no tests of its own**. `ci` on the tagged commit
> covers everything except `DAILY_ONLY`; for those, the nightly verdict may be up
> to a day (or more, if it only warned) older than the tagged commit. When that
> matters, run `gh workflow run nightly.yml` on `main` and wait before tagging.
>
> Either of the first two failing stops the release with an explicit error. So a mis-tag now costs
> you a failed workflow instead of a published binary nobody can reproduce from
> the default branch. Still tag **last**, after the release PR has merged and its
> CI is green — that is now the only sequence that works, rather than merely the
> recommended one.

**To cut a release:**

1. **Bump the version.** Two files are guarded — `guide_test.go` fails if they
   disagree:
   - the badge in `README.md`
   - `machinVersion` in `guide.go`

   Two more are version-stamped but have **no automated guard**, so they drift
   silently (`SPEC.md` had fallen three releases behind by v0.124.0):
   - the `Version` line in `SPEC.md`
   - a new section at the top of `CHANGELOG.md` (newest first)

   CI also enforces an **MFL coverage floor** (`make mfl-cov-floor`, #589): a
   ratchet set just under what the MFL suites measure today. If you added tests,
   raise it; lowering it is allowed but must be deliberate and explained in the
   commit.

   If you touched a **bundled skill** under `skills/`, also run
   `tools/sync-plugin-skills.sh` — `TestPluginSkillsInSync` requires
   `skills/<name>/SKILL.md` and `plugins/machin/skills/<name>/SKILL.md` to be
   byte-identical, and a release that ships a stale bundled skill documents
   caveats the release just removed.

2. **Open a PR and merge it** (`main` is protected). Commit subject:
   ```
   release: vX.Y.Z (one-line summary)
   ```
   Wait for the `gate` check; a `release` check showing `CANCELLED` from an
   earlier aborted tag build does not block the merge.

3. **Tag the merged commit and push the tag:**
   ```bash
   git checkout main && git pull --ff-only
   git tag -a vX.Y.Z -m "MFL vX.Y.Z" && git push origin vX.Y.Z
   ```

4. The workflow builds `machin-vX.Y.Z-<os>-<arch>` for **linux/{amd64,arm64}**,
   **darwin/{amd64,arm64}**, and **windows/amd64** (`.exe`), plus
   `SHA256SUMS.txt`, and publishes them. Watch it:
   ```bash
   gh run list --workflow=release.yml --limit 1
   gh run watch <run-id> --exit-status
   ```

**Release snags that cost real time (v0.142.1):**

- **Tagged too early?** The squash merge creates a *fresh* `ci` run on `main`
  for the new commit — the release PR's green check was on the branch, not the
  squash SHA. Tag before that run finishes and the verify step reads
  `ci conclusion: none` and fails. Recovery is **not** a re-tag: wait for the
  `ci` run on the tagged SHA to go green, then `gh run rerun <release-run-id>`
  — the workflow re-verifies and proceeds.
- **The workflow that runs is the one AT THE TAG COMMIT.** A fix to
  `release.yml` merged after tagging changes nothing for that tag — the run
  still executes the old file. Either land workflow fixes *before* tagging, or
  move the tag forward (`git tag -f vX.Y.Z <new-main-sha>` + `git push -f`) —
  safe while the release never published assets.
- **Test setup lives in one place.** v0.142.1 died because release.yml had its
  own `go test` line without ci.yml's `-timeout`. release.yml no longer runs
  tests; `ci.yml` and `nightly.yml` share `.github/actions/test-env`. A change to
  how tests are invoked must be checked in both (`tools/ci-shard.sh` and
  `nightly.yml`).
- **Wall-clock:** `ci` takes under 5min per PR and per `main` commit, the release
  run about 1min. To go faster still, batch pending changes into the single
  release PR, pre-stage the `release/vX.Y.Z` branch while the feature PR's CI
  runs, and arm `gh pr merge --squash --auto --delete-branch`.

5. **Verify the assets landed — and that the shipped binary is the version you
   think it is:**
   ```bash
   gh release view vX.Y.Z --json assets -q '[.assets[].name]'
   gh release download vX.Y.Z --pattern 'machin-vX.Y.Z-linux-amd64' -O /tmp/m
   chmod +x /tmp/m && /tmp/m guide | head -c 60
   ```
   Then refresh your own install (`make install`) — the guide catalog is compiled
   **into** the binary, so a stale `machin` on `PATH` advertises a stale feature
   set (this is what produced #196).

### Surfaces that are NOT part of a release

These were previously listed as release steps. Both claims were wrong, and
following them destroys information:

- **`docs/index.html`** — its badge reads `v0.106.0 · the compiler now compiles
  itself`. That is a **milestone announcement**, not a version stamp: it records
  *when self-hosting landed*. Change it only when a release is itself a milestone
  worth announcing on the landing page — and then change the words too, not just
  the number.
- **`docs/changelog-YYYY-MM.*`** — these are **product/marketing** pages (feature
  cards, a month's narrative) indexed by `docs/changelog.html`. They carry no
  version numbers at all, and only `2026-06` exists. Writing one is a periodic
  marketing task, not a per-release step.

`selfhost/server.mfl` renders `MFL <version>` on the page it serves and had been
stuck at `0.4.1` for ~119 releases. It is hand-maintained with no guard — bump it
when you remember, or better, add a test pinning it to `machinVersion` so it stops
drifting.

Notes:
- The workflow is **idempotent for a tag**: if a release already exists for the
  tag (e.g. hand-authored), it overwrites assets (`--clobber`); otherwise it
  creates the release with `--generate-notes`. To re-run a build for an existing
  tag, delete and re-push the tag.
- machin is **pure Go** (no cgo), so binaries are static (~2 MB) and
  cross-compile cleanly. The shipped binary is a **compiler frontend** — it
  emits C and invokes `cc`/`gcc`/`clang` at build time, so end users still need
  a C compiler on PATH. The compiler frontend defaults to `cc`; set `CC` to
  override it, e.g. `CC=clang machin build app.mfl -o app`. Say so in release notes.
- Versioning: minor bump (`v0.X.0`) for new language/library features, patch
  (`v0.X.Y`) for fixes and tooling/CI.
