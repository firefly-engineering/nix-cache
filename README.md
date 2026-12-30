# nix-cache

A Nix binary cache for firefly-engineering on a plain bucket: push from CI, public reads,
stateless garbage collection.

Read [`docs/spec.md`](docs/spec.md): the initial scope, and what is still to decide.

## Push from a workflow

Build, then hand the store paths to the action, one per line. Nix must be installed in the job,
which runs on Linux or on an Apple silicon Mac.

```yaml
- id: build
  run: |
    paths=$(nix build --no-link --print-out-paths .#default)
    { echo 'paths<<EOF'; echo "$paths"; echo EOF; } >> "$GITHUB_OUTPUT"
- uses: firefly-engineering/nix-cache@main
  if: github.event_name == 'push' # a pull request from a fork has no secrets
  with:
    paths: ${{ steps.build.outputs.paths }}
    access-key-id: ${{ secrets.NIX_CACHE_PUSH_ACCESS_KEY_ID }}
    secret-access-key: ${{ secrets.NIX_CACHE_PUSH_SECRET_ACCESS_KEY }}
    signing-key: ${{ secrets.NIX_CACHE_SIGNING_KEY }}
```

It pushes the whole closure of each path, and records the paths as roots, which keep it in the
cache. A path whose closure the cache already holds is only recorded: it need not be in the job's
store. Nix fetches any other path missing from that store from the job's substituters. A job that
uses the action twice gives each use its own `name`. The other inputs are in
[`action.yml`](action.yml). The push goes to the organisation's cache unless `cache` names another
bucket. The secrets are listed in [`docs/cache.md`](docs/cache.md), and are visible to the
repositories named there.

Outside GitHub Actions, `nix-cache push` does the same: see `nix-cache help`.

## Read from the cache

In a workflow, after Nix is installed and before anything is built:

```yaml
- uses: firefly-engineering/nix-cache/substituter@main
```

Its outputs `substituter` and `public-key` give the two values to a step that needs them. On a
machine, two lines in `nix.conf`:

```
extra-substituters = https://nix-cache.firefly.engineering
extra-trusted-public-keys = nix-cache.firefly.engineering-1:1fSDm8pYmZv1D3Lh01rjH98hF1cXShcpRJwyLa2FDLQ=
```

## Development

`direnv allow` or `nix develop`, then `just check`. [`AGENTS.md`](AGENTS.md) has the conventions.
