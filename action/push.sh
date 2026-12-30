#!/usr/bin/env bash
# The step of action.yml: fills the flags of `nix-cache push` from the workflow's context.
set -euo pipefail

: "${NIX_CACHE_SIGNING_KEY:?the signing-key input is empty}"
# One the job got for something else would not go with the action's key.
unset AWS_SESSION_TOKEN

sha256() {
    if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi
}

# GITHUB_JOB is the same for every leg of a matrix, and for the jobs of that name in two workflows.
# The digest tells them apart, and is the same at the next commit.
digest=$(printf '%s\n' "$GITHUB_WORKFLOW" "$GITHUB_JOB" "$PUSH_MATRIX" "$PUSH_NAME" | sha256 | cut -c1-12)
job="$GITHUB_JOB-$RUNNER_OS-$RUNNER_ARCH-$digest"
# Nor is GITHUB_RUN_ID of one job. Nothing has to find the lock again: a random part is enough.
random=$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')

# The run id and attempt keep a failed re-run from replacing an earlier attempt's roots file.
args=(
    --to "$PUSH_CACHE"
    --repo "$GITHUB_REPOSITORY"
    --ref "$GITHUB_REF"
    --commit "$GITHUB_SHA.$GITHUB_RUN_ID.$GITHUB_RUN_ATTEMPT"
    --job "$job"
    --run-id "$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT-$random"
)
if [ "$PUSH_REQUIRE_PATHS" = true ]; then
    args+=(--require-paths)
fi

# The action's own directory is this flake at the ref the workflow names.
package=$(env -u NIX_CACHE_SIGNING_KEY -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY \
    nix --extra-experimental-features "nix-command flakes" build --accept-flake-config \
    --no-link --print-out-paths "path:$GITHUB_ACTION_PATH#nix-cache")

# exec: the runner signals this process when the job is cancelled, and nix-cache then removes its
# lock. RUNNER_TEMP is emptied after the job, should it be killed before it removes the signing key.
export TMPDIR="$RUNNER_TEMP"
exec "$package/bin/nix-cache" push "${args[@]}" <<<"$PUSH_PATHS"
