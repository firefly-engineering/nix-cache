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
    cache: s3://<bucket>?endpoint=<host>&region=<region>
    access-key-id: ${{ secrets.<name> }}
    secret-access-key: ${{ secrets.<name> }}
    signing-key: ${{ secrets.<name> }}
```

It pushes the whole closure of each path, and records the paths as roots, which keep it in the
cache. A job that uses the action twice gives each use its own `name`. The other inputs are in
[`action.yml`](action.yml). The bucket and the names of its secrets do not exist yet:
[#3](https://github.com/firefly-engineering/nix-cache/issues/3) creates them.

Outside GitHub Actions, `nix-cache push` does the same: see `nix-cache help`.

## Read from the cache

Two lines in `nix.conf`, with the cache's hostname and public key:

```
extra-substituters = https://<hostname>
extra-trusted-public-keys = <hostname>-1:<public key>
```

## Development

`direnv allow` or `nix develop`, then `just check`. [`AGENTS.md`](AGENTS.md) has the conventions.
