package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/nix-cache/internal/cachetest"
)

const (
	sweepScriptPath   = "../../.github/scripts/sweep.sh"
	sweepWorkflowPath = "../../.github/workflows/sweep.yml"
)

type sweepScriptResult struct {
	status  int
	stdout  string
	stderr  string
	summary string
	args    []string
	envText string
}

// execSweepScript runs .github/scripts/sweep.sh with env merged over the minimal required
// environment, returning its exit status, stdout, stderr, and written job summary.
func execSweepScript(t *testing.T, extraEnv map[string]string) sweepScriptResult {
	t.Helper()
	dir := t.TempDir()
	summaryFile := filepath.Join(dir, "summary.md")
	env := map[string]string{
		"PATH":                os.Getenv("PATH"),
		"TMPDIR":              dir,
		"GITHUB_STEP_SUMMARY": summaryFile,
	}
	maps.Copy(env, extraEnv)
	envList := make([]string, 0, len(env))
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}

	cmd := exec.CommandContext(t.Context(), sweepScriptPath)
	cmd.Env = envList
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	status := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("running %s: %v", sweepScriptPath, err)
		}
		status = exitErr.ExitCode()
	}

	summaryRaw, _ := os.ReadFile(summaryFile)
	return sweepScriptResult{
		status:  status,
		stdout:  outBuf.String(),
		stderr:  errBuf.String(),
		summary: string(summaryRaw),
	}
}

// runSweepScript runs .github/scripts/sweep.sh with a fake nix-cache binary that records its
// arguments and environment, prints fakeOut/fakeErr, and exits with fakeExit.
func runSweepScript(t *testing.T, extraEnv map[string]string, fakeOut, fakeErr string, fakeExit int) sweepScriptResult {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	envFile := filepath.Join(dir, "env")
	outFixture := filepath.Join(dir, "fake.out")
	errFixture := filepath.Join(dir, "fake.err")
	fakeBin := filepath.Join(dir, "fake-nix-cache")

	if err := os.WriteFile(outFixture, []byte(fakeOut), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(errFixture, []byte(fakeErr), 0o600); err != nil {
		t.Fatal(err)
	}
	// Fake nix-cache: records one argument per line, dumps env, replays fixture output.
	script := "#!/usr/bin/env bash\n" +
		"printf '%s\\n' \"$@\" > " + shellQuote(argsFile) + "\n" +
		"env > " + shellQuote(envFile) + "\n" +
		"cat " + shellQuote(outFixture) + "\n" +
		"cat " + shellQuote(errFixture) + " >&2\n" +
		"exit " + strconv.Itoa(fakeExit) + "\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil { //nolint:gosec // test executable
		t.Fatal(err)
	}

	env := map[string]string{
		"NIX_CACHE_BIN":         fakeBin,
		"SWEEP_CACHE":           "s3://nix-cache?endpoint=https://example.invalid&region=auto",
		"AWS_ACCESS_KEY_ID":     "test-access-key-id",
		"AWS_SECRET_ACCESS_KEY": "test-secret-access-key",
	}
	maps.Copy(env, extraEnv)
	res := execSweepScript(t, env)

	if raw, err := os.ReadFile(argsFile); err == nil {
		trimmed := strings.TrimSuffix(string(raw), "\n")
		if trimmed != "" {
			res.args = strings.Split(trimmed, "\n")
		}
	}
	envRaw, _ := os.ReadFile(envFile)
	res.envText = string(envRaw)
	return res
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

const cleanSweepReport = "roots kept: 3, in 2 roots files\n" +
	"paths marked: 10\n" +
	"objects removed to trash/: 0, 0 bytes\n" +
	"incomplete roots files: 0\n" +
	"missing references: 0\n"

func TestSweepScriptDryRunGating(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		env        map[string]string
		wantDryRun bool
		wantRet    string
		wantGrace  string
	}{
		{
			name:       "scheduled run with SWEEP_DELETES unset is a dry run",
			env:        nil,
			wantDryRun: true,
			wantRet:    "30d",
			wantGrace:  "7d",
		},
		{
			name:       "manual dispatch dry-run=false with SWEEP_DELETES unset is still a dry run",
			env:        map[string]string{"SWEEP_DRY_RUN": "false"},
			wantDryRun: true,
			wantRet:    "30d",
			wantGrace:  "7d",
		},
		{
			name:       "SWEEP_DELETES=false with dry-run=false is a dry run",
			env:        map[string]string{"SWEEP_DELETES": "false", "SWEEP_DRY_RUN": "false"},
			wantDryRun: true,
			wantRet:    "30d",
			wantGrace:  "7d",
		},
		{
			name:       "SWEEP_DELETES=TRUE (wrong case) is a dry run",
			env:        map[string]string{"SWEEP_DELETES": "TRUE", "SWEEP_DRY_RUN": "false"},
			wantDryRun: true,
			wantRet:    "30d",
			wantGrace:  "7d",
		},
		{
			name:       "SWEEP_DELETES=true with manual dry-run=true is a dry run",
			env:        map[string]string{"SWEEP_DELETES": "true", "SWEEP_DRY_RUN": "true"},
			wantDryRun: true,
			wantRet:    "30d",
			wantGrace:  "7d",
		},
		{
			name:       "SWEEP_DELETES=true on schedule (empty dry-run) removes",
			env:        map[string]string{"SWEEP_DELETES": "true"},
			wantDryRun: false,
			wantRet:    "30d",
			wantGrace:  "7d",
		},
		{
			name:       "SWEEP_DELETES=true with manual dry-run=false removes",
			env:        map[string]string{"SWEEP_DELETES": "true", "SWEEP_DRY_RUN": "false"},
			wantDryRun: false,
			wantRet:    "30d",
			wantGrace:  "7d",
		},
		{
			name: "custom retention and grace are passed through",
			env: map[string]string{
				"SWEEP_RETENTION": "14d",
				"SWEEP_GRACE":     "48h",
			},
			wantDryRun: true,
			wantRet:    "14d",
			wantGrace:  "48h",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := runSweepScript(t, tc.env, cleanSweepReport, "", 0)
			if res.status != 0 {
				t.Fatalf("status = %d, stderr = %q", res.status, res.stderr)
			}
			wantArgs := []string{"sweep", "--retention", tc.wantRet, "--grace", tc.wantGrace}
			if tc.wantDryRun {
				wantArgs = append(wantArgs, "--dry-run")
			}
			wantArgs = append(wantArgs, "s3://nix-cache?endpoint=https://example.invalid&region=auto")
			if !slices.Equal(res.args, wantArgs) {
				t.Errorf("args = %q, want %q", res.args, wantArgs)
			}
			if slices.Contains(res.args, "--delete-unrooted") || slices.Contains(res.args, "--break-lock") {
				t.Errorf("forbidden flag in args: %q", res.args)
			}
			for _, secret := range []string{"test-access-key-id", "test-secret-access-key"} {
				if strings.Contains(res.stdout, secret) || strings.Contains(res.stderr, secret) || strings.Contains(res.summary, secret) {
					t.Errorf("secret %q leaked into output", secret)
				}
			}
		})
	}
}

func TestSweepScriptUnsetsSessionToken(t *testing.T) {
	t.Parallel()
	res := runSweepScript(t, map[string]string{"AWS_SESSION_TOKEN": "stale-token"}, cleanSweepReport, "", 0)
	if res.status != 0 {
		t.Fatalf("status = %d, stderr = %q", res.status, res.stderr)
	}
	if strings.Contains(res.envText, "AWS_SESSION_TOKEN=") {
		t.Errorf("AWS_SESSION_TOKEN was not unset before invoking nix-cache")
	}
}

func TestSweepScriptSummaryDryAndReal(t *testing.T) {
	t.Parallel()
	report := "remove\t1024\tabc.narinfo\t/nix/store/abc-dead\n" +
		"remove\t4096\tnar/def.nar.xz\n" +
		"roots kept: 5, in 2 roots files\n" +
		"paths marked: 18\n" +
		"objects removed to trash/: 2, 5120 bytes\n" +
		"incomplete roots files: 0\n" +
		"missing references: 0\n"

	dry := runSweepScript(t, nil, report, "dry run: nothing is removed\n", 0)
	if dry.status != 0 {
		t.Fatalf("dry run status = %d, stderr = %q", dry.status, dry.stderr)
	}
	for _, want := range []string{
		"## Sweep (dry run)",
		"Dry run: nothing was removed.",
		"`30d`",
		"`7d`",
		"5, in 2 roots files",
		"18",
		"Would remove to `trash/`",
		"2, 5120 bytes",
		"abc.narinfo",
		"nar/def.nar.xz",
	} {
		if !strings.Contains(dry.summary, want) {
			t.Errorf("dry summary lacks %q:\n%s", want, dry.summary)
		}
	}
	if dry.stdout != report {
		t.Errorf("stdout = %q, want %q", dry.stdout, report)
	}

	real := runSweepScript(t, map[string]string{"SWEEP_DELETES": "true"}, report, "", 0)
	if real.status != 0 {
		t.Fatalf("real run status = %d, stderr = %q", real.status, real.stderr)
	}
	for _, want := range []string{
		"## Sweep\n",
		"Removed to `trash/`",
		"2, 5120 bytes",
		"Objects removed to <code>trash/</code> (2)",
	} {
		if !strings.Contains(real.summary, want) {
			t.Errorf("real summary lacks %q:\n%s", want, real.summary)
		}
	}
	if strings.Contains(real.summary, "dry run") {
		t.Errorf("real summary mentions dry run:\n%s", real.summary)
	}
}

func TestSweepScriptDryRunWarningInSummary(t *testing.T) {
	t.Parallel()
	report := "remove\t1024\tabc.narinfo\t/nix/store/abc-dead\n" +
		"roots kept: 0, in 0 roots files\n" +
		"paths marked: 0\n" +
		"objects removed to trash/: 1, 1024 bytes\n" +
		"incomplete roots files: 0\n" +
		"missing references: 0\n"
	warn := "dry run: nothing is removed\n" +
		"nix-cache: warning: no path is marked; a real sweep would refuse without --delete-unrooted\n"

	res := runSweepScript(t, nil, report, warn, 0)
	if res.status != 0 {
		t.Fatalf("status = %d, stderr = %q", res.status, res.stderr)
	}
	for _, want := range []string{"[!WARNING]", "no path is marked", "--delete-unrooted"} {
		if !strings.Contains(res.summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, res.summary)
		}
	}
}

func TestSweepScriptFailsOnMissingReferencesAfterSummary(t *testing.T) {
	t.Parallel()
	report := "missing\t/nix/store/lost1\tnamed by /nix/store/parent\n" +
		"missing\t/nix/store/lost2\tnamed by /nix/store/parent\n" +
		"roots kept: 4, in 2 roots files\n" +
		"paths marked: 12\n" +
		"objects removed to trash/: 0, 0 bytes\n" +
		"incomplete roots files: 0\n" +
		"missing references: 2\n"

	res := runSweepScript(t, nil, report, "dry run: nothing is removed\n", 0)
	if res.status == 0 {
		t.Fatalf("status = 0, want non-zero when missing references > 0")
	}
	for _, want := range []string{
		"4, in 2 roots files",
		"12",
		"0, 0 bytes",
		"| Missing references | 2 |",
		"/nix/store/lost1",
		"/nix/store/lost2",
	} {
		if !strings.Contains(res.summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, res.summary)
		}
	}
	if !strings.Contains(res.stderr, "2 missing reference") {
		t.Errorf("stderr lacks missing reference error: %q", res.stderr)
	}
}

func TestSweepScriptFailureStillWritesSummary(t *testing.T) {
	t.Parallel()
	partial := "remove\t100\ta.narinfo\t/nix/store/a\n" +
		"roots kept: 1, in 1 roots files\n" +
		"paths marked: 1\n" +
		"objects removed to trash/: 1, 100 bytes\n" +
		"incomplete roots files: 0\n" +
		"missing references: 0\n"
	errMsg := "nix-cache: remove nar/b.nar.xz: copy failed\n"

	res := runSweepScript(t, map[string]string{"SWEEP_DELETES": "true"}, partial, errMsg, 1)
	if res.status != 1 {
		t.Fatalf("status = %d, want 1", res.status)
	}
	for _, want := range []string{"[!CAUTION]", "copy failed", "1, 100 bytes", "a.narinfo"} {
		if !strings.Contains(res.summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, res.summary)
		}
	}
}

func TestSweepScriptTruncatesLargeSummaryList(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := range 205 {
		fmt.Fprintf(&b, "remove\t10\tnar/%03d.nar.xz\n", i)
	}
	b.WriteString("roots kept: 1, in 1 roots files\n")
	b.WriteString("paths marked: 1\n")
	b.WriteString("objects removed to trash/: 205, 2050 bytes\n")
	b.WriteString("incomplete roots files: 0\n")
	b.WriteString("missing references: 0\n")

	res := runSweepScript(t, nil, b.String(), "", 0)
	if res.status != 0 {
		t.Fatalf("status = %d, stderr = %q", res.status, res.stderr)
	}
	if !strings.Contains(res.summary, "5 more in the job log") {
		t.Errorf("summary did not note truncation:\n%s", res.summary)
	}
	if strings.Contains(res.summary, "nar/204.nar.xz") {
		t.Errorf("summary included truncated entry nar/204.nar.xz")
	}
	if !strings.Contains(res.stdout, "nar/204.nar.xz") {
		t.Errorf("stdout truncated full report")
	}
}

func TestSweepScriptWithRealNixCacheBinary(t *testing.T) {
	t.Parallel()
	cacheDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cacheDir, "nix-cache-info"), []byte("StoreDir: /nix/store\nWantMassQuery: 1\nPriority: 41\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	res := execSweepScript(t, map[string]string{
		asProgram:       "1",
		"NIX_CACHE_BIN": exe,
		"SWEEP_CACHE":   cacheDir,
	})
	if res.status != 0 {
		t.Fatalf("sweep.sh with real nix-cache exited %d\nstdout: %s\nstderr: %s", res.status, res.stdout, res.stderr)
	}
	for _, want := range []string{
		"## Sweep (dry run)",
		"| Cache objects | 1, 51 bytes (51 B) |",
		"| — NARs | 0, 0 bytes (0 B) |",
		"| — narinfos | 0, 0 bytes (0 B) |",
		"| — roots files | 0, 0 bytes (0 B) |",
		"| — locks | 0, 0 bytes (0 B) |",
		"| — trash | 0, 0 bytes (0 B) |",
		"| — other | 1, 51 bytes (51 B) |",
		"| Roots kept | 0, in 0 roots files |",
		"| Paths marked | 0 |",
		"| Would remove to `trash/` | 0, 0 bytes |",
		"| Incomplete roots files | 0 |",
		"| Missing references | 0 |",
	} {
		if !strings.Contains(res.summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, res.summary)
		}
	}
	if !strings.Contains(res.stderr, "--dry-run") {
		t.Errorf("stderr log did not show --dry-run in rendered command: %q", res.stderr)
	}
}

// A push that never copied its roots leaves the job green; a hole under a path in the cache does not.
func TestSweepScriptTellsAnIncompleteRootsFileFromAMissingReference(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	lost := c.Add("lost", "lost")
	app := c.Add("app", "app", lost)
	c.Roots("o/r/main/1-job", 2*day, app)
	c.Roots("o/r/main/2-job", day, c.Build("never1", "never1"), c.Build("never2", "never2"))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{asProgram: "1", "NIX_CACHE_BIN": exe, "SWEEP_CACHE": c.Dir}
	const incomplete = "incomplete\troots/o/r/main/2-job\t2 of 2 roots absent\n"

	res := execSweepScript(t, env)
	if res.status != 0 {
		t.Errorf("status = %d with an incomplete roots file, want 0; stderr %q", res.status, res.stderr)
	}
	if strings.Count(res.stdout, "incomplete\t") != 1 || strings.Contains(res.stdout, "missing\t") {
		t.Errorf("want one incomplete line and no missing one:\n%s", res.stdout)
	}
	for _, want := range []string{
		"### Incomplete roots files", incomplete, "| Incomplete roots files | 1 |", "| Missing references | 0 |",
	} {
		if !strings.Contains(res.summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, res.summary)
		}
	}

	c.Remove(c.NAR(lost))
	c.Remove(c.Narinfo(lost))
	res = execSweepScript(t, env)
	if res.status != 1 || !strings.Contains(res.stderr, "1 missing reference") {
		t.Errorf("status = %d with a missing reference, want 1; stderr %q", res.status, res.stderr)
	}
	for _, want := range []string{incomplete, "missing\t" + lost + "\tnamed by " + app + "\n"} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("report lacks %q:\n%s", want, res.stdout)
		}
	}
}

func TestSweepWorkflow(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(sweepWorkflowPath)
	if err != nil {
		t.Fatalf("read %s: %v", sweepWorkflowPath, err)
	}
	text := string(raw)

	for _, want := range []string{
		"schedule:",
		"cron:",
		"workflow_dispatch:",
		"dry-run:",
		"retention:",
		`default: "30d"`,
		"grace:",
		`default: "7d"`,
		"concurrency:",
		"cancel-in-progress: false",
		"runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}",
		"SWEEP_DELETES: ${{ vars.SWEEP_DELETES }}",
		"SWEEP_DRY_RUN: ${{ inputs.dry-run }}",
		"SWEEP_RETENTION: ${{ inputs.retention }}",
		"SWEEP_GRACE: ${{ inputs.grace }}",
		"AWS_ACCESS_KEY_ID: ${{ secrets.NIX_CACHE_SWEEP_ACCESS_KEY_ID }}",
		"AWS_SECRET_ACCESS_KEY: ${{ secrets.NIX_CACHE_SWEEP_SECRET_ACCESS_KEY }}",
		"SWEEP_CACHE: s3://nix-cache?endpoint=https://2ba4549d287e7a7be07d486016086399.r2.cloudflarestorage.com&region=auto",
		"./.github/scripts/sweep.sh",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%s lacks %q", sweepWorkflowPath, want)
		}
	}
	for _, forbid := range []string{
		"NIX_CACHE_PUSH_",
		"--delete-unrooted",
		"--break-lock",
	} {
		if strings.Contains(text, forbid) {
			t.Errorf("%s must not contain %q", sweepWorkflowPath, forbid)
		}
	}

	staleMinutes := int(newLocks(system{}, io.Discard).Stale.Minutes())
	foundTimeout := false
	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		val, ok := strings.CutPrefix(trimmed, "timeout-minutes:")
		if !ok {
			continue
		}
		foundTimeout = true
		mins, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil {
			t.Fatalf("parse timeout-minutes %q: %v", val, err)
		}
		if mins <= 0 || mins >= staleMinutes {
			t.Errorf("timeout-minutes = %d, want in (0, %d) (under stale-lock age)", mins, staleMinutes)
		}
	}
	if !foundTimeout {
		t.Errorf("%s sets no timeout-minutes", sweepWorkflowPath)
	}
}
