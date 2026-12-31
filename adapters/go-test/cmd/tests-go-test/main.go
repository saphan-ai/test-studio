// Command tests-go-test runs a Go package's tests and reports every test to a Test Studio core,
// following the test runner specification v1. Usage:
//
//	tests-go-test [-project NAME] [-mock NAME]... [-scenarios FILE] [-per-package] [packages] [-- go test flags]
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/saphan-ai/test-studio/adapters/go-test/gotest"
	"github.com/saphan-ai/test-studio/adapters/go-test/reporter"
)

type mockList []string

func (m *mockList) String() string     { return strings.Join(*m, ",") }
func (m *mockList) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Environ(), os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args, environ []string, stdout, stderr io.Writer) int {
	own, goArgs := args, []string(nil)
	for i, a := range args {
		if a == "--" {
			own, goArgs = args[:i], args[i+1:]
			break
		}
	}
	fs := flag.NewFlagSet(reporter.Name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "project name reported to the core (default: the Go module path)")
	var mocks mockList
	fs.Var(&mocks, "mock", "a mock to ask for when a standalone test run is opened; repeatable")
	perPackage := fs.Bool("per-package", false, "run one go test process per package; no per-test trace context")
	var scenarios string
	fs.Func("scenarios", "a file that names the mock scenario a test needs; not with -per-package", func(v string) error {
		if v == "" { // an empty name, from an unset shell variable say, must not read as "no file"
			return errors.New("it names no file")
		}
		scenarios = v
		return nil
	})
	if err := fs.Parse(own); err != nil {
		return reporter.ExitRefused
	}
	pkgs := fs.Args()
	if len(pkgs) == 0 {
		pkgs = []string{"."}
	}
	if err := gotest.CheckArgs(goArgs); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", reporter.Name, err)
		return reporter.ExitRefused
	}
	runner := newRunner(environ, pkgs, goArgs)
	if *project == "" {
		*project = defaultProject(ctx, runner.Environ)
	}
	return reporter.Run(ctx, reporter.Config{
		Environ: environ, Project: *project, Mocks: mocks, Stdout: stdout, Stderr: stderr, Runner: runner, PerPackage: *perPackage,
		Scenarios: scenarios,
	})
}

// newRunner builds the runner of every go command. Its environment is the adapter's own with the
// adapter's credentials removed, so that the user's tests never inherit them.
func newRunner(environ, pkgs, goArgs []string) gotest.Runner {
	return gotest.Runner{Packages: pkgs, GoArgs: goArgs, Environ: reporter.Scrub(environ)}
}

// defaultProject is the module path of the current directory, or the directory's own name.
func defaultProject(ctx context.Context, environ []string) string {
	cmd := exec.CommandContext(ctx, "go", "list", "-m")
	cmd.Env = environ
	var out bytes.Buffer
	cmd.Stdout = &out
	if cmd.Run() == nil {
		if mod := strings.TrimSpace(out.String()); mod != "" && !strings.Contains(mod, "\n") {
			return mod
		}
	}
	if wd, err := os.Getwd(); err == nil {
		return filepath.Base(wd)
	}
	return reporter.Name
}
