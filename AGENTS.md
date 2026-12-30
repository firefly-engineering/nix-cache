# AGENTS.md

nix-cache is firefly-engineering's Nix binary cache on a plain bucket: CI pushes closures to it,
anyone reads it over HTTPS, and a stateless sweep moves to `trash/` what no kept root reaches.
There is no server and no database. Read [`docs/spec.md`](docs/spec.md) first; terms are in
[`GLOSSARY.md`](GLOSSARY.md).

## Layout

| Path | Holds |
|---|---|
| `cmd/nix-cache/` | the binary's entry point: arguments in, report out |
| `internal/storage/` | what a cache is stored in: the interface, a directory, and an S3 bucket |
| `internal/narinfo/` | the narinfo parser |
| `internal/push/` | the push: lock, roots file, `nix copy` |
| `internal/sweep/` | the sweep |
| `internal/lock/` | the locks between pushes and a sweep |
| `internal/cachetest/` | caches for tests, built by the real `nix` on `PATH`, and an S3 server in process |
| `action.yml`, `action/push.sh` | the GitHub action around `nix-cache push`, for other repositories |
| `substituter/action.yml` | the GitHub action that makes a job read from the cache |
| `.github/workflows/sweep.yml`, `.github/scripts/sweep.sh` | the weekly sweep workflow and its runner |
| `nix/package.nix` | the package |
| `docs/spec.md` | the specification |
| `docs/cache.md` | the real bucket: its names, hostname, public key, secrets and sweep runbook |
| `docs/agents/` | how agents use the issue tracker, the triage labels and the domain docs |

## Development

- `direnv allow` or `nix develop`: the toolchain comes from toolbox (`go-toolchain`, `just`,
  `nix-toolchain`, `vcs-toolchain`). Add tools there, not ad hoc. Exception: `nix` comes from the
  flake's pinned `nixpkgs` because toolbox's `nix` is not in a binary cache.
- `just check` runs fmt-check, lint and tests; `just flake-check` runs `nix flake check`.
  CI runs both.
- Every x86_64 Linux CI job uses `runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}`, never a
  hardcoded label; `just check` enforces it. `CI_RUNNER` is a repo variable, flipped org-wide by
  `just ci-runner` in firefly-engineering/.org.
- `goToolchainVersion` in `flake.nix` picks one toolbox `go-toolchain` version for both the
  shell and the package.
- `vendorHash` in `nix/package.nix` changes with `go.mod` and `go.sum`: `just flake-check` fails
  on an old one, and prints the new.

## Conventions

- No package reads the environment or the working directory. `main` resolves them and passes
  them down, so tests stay parallel.
- No regex parsers: a narinfo is read by a parser of its format.
- A test builds its cache with the real `nix copy --to file://…`, in a temporary directory, and
  reaches no network.
- Nothing here deletes from a real bucket outside the sweep. `nix-cache sweep` removes unless given
  `--dry-run`, so whatever runs it on a real bucket passes that unless asked to remove.

## Agent skills

### Issue tracker

Issues live in GitHub Issues for firefly-engineering/nix-cache, via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Default vocabulary: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `GLOSSARY.md` at the repo root. See `docs/agents/domain.md`.
