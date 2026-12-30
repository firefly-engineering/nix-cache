// Command nix-cache keeps a Nix binary cache on a plain bucket: it sweeps what no kept root
// reaches, and will push closures with the roots that keep them (docs/spec.md).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// version is set by the package's build.
var version = "dev"

const usage = `usage: nix-cache <command>

A Nix binary cache on a plain bucket: see docs/spec.md.

  nix-cache sweep [flags] <cache>
                       delete what no kept root reaches from a cache
  nix-cache help       print this
  nix-cache version    print the version

sweep:
  --dry-run            delete nothing, take no lock, report what a sweep would delete
  --retention <age>    how long a roots file is kept once its ref and job have a newer one (30d)
  --grace <age>        the age under which nothing is deleted (7d)
  --wait <age>         how long to wait for the running pushes to end (1h)
  --stale <age>        the age past which the holder of a lock is taken for dead (6h)
  --break-lock         remove the lock of another sweep, if it is stale
  --delete-unrooted    delete narinfos even when no path is marked

An age is a number of days (30d) or a Go duration (36h).

A cache is a directory, its file:// URL, or a bucket, as Nix names it:
  s3://<bucket>?endpoint=<host or URL>&region=<region>
with the credentials in AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and, if any, AWS_SESSION_TOKEN.
`

// system is what the program takes from the process it runs in.
type system struct {
	dir    string // the working directory
	getenv func(string) string
	clock  func() time.Time
	http   s3.HTTPClient
	// holder tells a person who holds the locks this process takes.
	holder string
}

func main() {
	os.Exit(runProcess())
}

func runProcess() int {
	dir, err := os.Getwd()
	if err != nil {
		return fail(os.Stderr, err, 1)
	}
	// A signal cancels the context, and the command returns by its usual way out, which releases
	// its lock.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	// Left alone, a write to a closed standard output or error kills the process there and then.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	return run(ctx, os.Args[1:], system{
		dir:    dir,
		getenv: os.Getenv,
		clock:  time.Now,
		http:   awshttp.NewBuildableClient(),
		holder: holder(os.Getenv, os.Hostname, os.Getpid()),
	}, os.Stdout, os.Stderr)
}

// holder names this process: by its run in GitHub Actions, where a host's name says nothing.
func holder(getenv func(string) string, hostname func() (string, error), pid int) string {
	if id := getenv("GITHUB_RUN_ID"); id != "" {
		return fmt.Sprintf("%s/%s/actions/runs/%s", getenv("GITHUB_SERVER_URL"), getenv("GITHUB_REPOSITORY"), id)
	}
	host, err := hostname()
	if err != nil {
		host = "an unknown host"
	}
	return fmt.Sprintf("process %d on %s", pid, host)
}

// run is the program given its arguments, its surroundings and its two streams, and returns its
// exit status.
func run(ctx context.Context, args []string, sys system, out, errw io.Writer) int {
	if len(args) > 0 && args[0] == "sweep" {
		return runSweep(ctx, args[1:], sys, out, errw)
	}
	if len(args) == 1 {
		switch args[0] {
		case "help", "-h", "--help":
			return say(out, usage, 0)
		case "version", "--version":
			return say(out, version+"\n", 0)
		}
	}
	return say(errw, usage, 2)
}

// say writes text to w and returns status, or 1 when the write fails.
func say(w io.Writer, text string, status int) int {
	if _, err := fmt.Fprint(w, text); err != nil {
		return 1
	}
	return status
}

// fail reports err on w and returns status.
func fail(w io.Writer, err error, status int) int {
	return say(w, fmt.Sprintf("nix-cache: %v\n", err), status)
}
