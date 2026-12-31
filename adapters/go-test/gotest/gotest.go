// Package gotest is the reporter.Runner that uses the `go` command. It lists test items and
// supports both one process per test and one process per package.
package gotest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/saphan-ai/test-studio/adapters/go-test/reporter"
)

// Runner runs Go tests with the go command.
type Runner struct {
	GoBin    string   // the go command; "go" when empty
	Packages []string // package patterns, as `go test` takes them
	GoArgs   []string // flags added to every go test invocation, for example -race or -tags=x
	Environ  []string // the environment of every go command, KEY=value; already scrubbed of credentials
	Dir      string   // working directory of the go commands; the current one when empty
}

// refusedFlags are the go test flags that change which tests run, how often, or how the output is
// shaped, and so make an item's reported result differ from what the test did. The adapter owns
// the selection, count and JSON output flags, and the go command keeps the last value.
var refusedFlags = []string{"run", "skip", "count", "list", "json"}

// CheckArgs refuses go test flags (after `--`) that would make the adapter report a verdict it did
// not measure. It names the flag and the next act. Both the -flag and the -test.flag spellings,
// with one or two dashes and with or without =value, are refused; everything after -args belongs
// to the test binary and is not looked at.
func CheckArgs(goArgs []string) error {
	for _, a := range goArgs {
		if a == "-args" || a == "--args" {
			return nil
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		name = strings.TrimPrefix(name, "test.")
		for _, f := range refusedFlags {
			if name == f {
				return fmt.Errorf("the go test flag -%s after `--` was refused, because it would make a reported result differ from what the test did "+
					"(the adapter runs every test once and reads the result itself; -%s would override that, "+
					"so a failed test could be reported as passed or a listed test as an error). "+
					"NEXT — remove -%s (all of -%s are refused) and run again; to run fewer tests, name fewer packages", f, f, f, strings.Join(refusedFlags, ", -"))
			}
		}
	}
	return nil
}

// List implements reporter.Runner.
func (r Runner) List(ctx context.Context) ([]reporter.Item, error) {
	if err := CheckArgs(r.GoArgs); err != nil {
		return nil, err
	}
	args := append([]string{"test", "-list", ".*"}, r.GoArgs...)
	args = append(args, r.Packages...)
	out, err := r.command(ctx, args...).CombinedOutput()
	items := ParseList(string(out))
	if len(items) == 0 && err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, fmt.Errorf("the go command could not be run: %w", err)
		}
		return nil, fmt.Errorf("go test -list found nothing and exited with an error: %s", strings.TrimSpace(string(out)))
	}
	return items, nil
}

// Run implements reporter.Runner.
func (r Runner) Run(ctx context.Context, it reporter.Item, env []string) reporter.Outcome {
	if it.ListFailure != "" {
		return reporter.Outcome{Result: reporter.ResultError, Failure: it.ListFailure, Output: it.ListFailure}
	}
	args := append([]string{"test", "-json", "-count=1", "-run", "^" + regexp.QuoteMeta(it.Name) + "$"}, r.GoArgs...)
	args = append(args, it.Package)
	cmd := r.command(ctx, args...)
	cmd.Env = append(cmd.Env, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	runErr := cmd.Run()
	out, _ := Classify(it.Name, stdout.Bytes(), time.Since(start))
	if out.Result == reporter.ResultError && out.Failure == "" {
		out.Failure = strings.TrimSpace(stderr.String())
		if out.Failure == "" && runErr != nil {
			out.Failure = "go test " + it.Package + " reported no result for " + it.Name + ": " + runErr.Error()
		}
	}
	return out
}

// RunPackage runs the listed tests of one package together. Results are keyed by test name.
// env (KEY=value entries) is added to the environment of every go test process it starts.
// No per-step trace context can enter a test that is already running in this process.
func (r Runner) RunPackage(ctx context.Context, items []reporter.Item, env []string) map[string]reporter.Outcome {
	outcomes := make(map[string]reporter.Outcome, len(items))
	if len(items) == 0 {
		return outcomes
	}
	pkg := items[0].Package
	if items[0].ListFailure != "" {
		outcomes[""] = reporter.Outcome{Result: reporter.ResultError, Failure: items[0].ListFailure, Output: items[0].ListFailure}
		return outcomes
	}
	names := make([]string, 0, len(items))
	for _, it := range items {
		names = append(names, regexp.QuoteMeta(it.Name))
	}
	selection := "^(" + strings.Join(names, "|") + ")$"
	args := append([]string{"test", "-json", "-count=1", "-run", selection}, r.GoArgs...)
	args = append(args, pkg)
	cmd := r.command(ctx, args...)
	cmd.Env = append(cmd.Env, env...)
	stdout, pipeErr := cmd.StdoutPipe()
	if pipeErr != nil {
		for _, it := range items {
			outcomes[it.Name] = r.Run(ctx, it, env)
		}
		return outcomes
	}
	var stderr limitedOutput
	cmd.Stderr = &stderr
	states := make(map[string]*packageTestState, len(items))
	for _, it := range items {
		states[it.Name] = &packageTestState{}
	}
	var pkgOut limitedOutput
	start := time.Now()
	var runErr error
	if err := cmd.Start(); err != nil {
		runErr = err
	} else {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
		for sc.Scan() {
			var ev testEvent
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				_, _ = pkgOut.Write(sc.Bytes())
				continue
			}
			if ev.Test == "" {
				if ev.Action == "output" {
					_, _ = pkgOut.Write([]byte(ev.Output))
				}
				continue
			}
			name, _, _ := strings.Cut(ev.Test, "/")
			state := states[name]
			if state == nil {
				continue
			}
			if ev.Test == name && ev.Action == "run" {
				state.started = true
			}
			if ev.Test == name && (ev.Action == "pass" || ev.Action == "fail" || ev.Action == "skip") {
				state.result, state.elapsed = ev.Action, ev.Elapsed
			}
			if ev.Action == "output" {
				if panicked([]string{ev.Output}) {
					state.panicked = true
				}
				_, _ = state.output.Write([]byte(ev.Output))
			}
		}
		if err := sc.Err(); err != nil {
			_, _ = pkgOut.Write([]byte(err.Error()))
		}
		runErr = cmd.Wait()
	}
	wall := time.Since(start)
	_, _ = pkgOut.Write([]byte(stderr.String()))
	for _, it := range items {
		state := states[it.Name]
		if !state.started {
			outcomes[it.Name] = r.Run(ctx, it, env)
			continue
		}
		out := state.outcome(pkgOut.String(), wall)
		if out.Result == reporter.ResultError && out.Failure == "" && runErr != nil {
			out.Failure = "go test " + pkg + " reported no result for " + it.Name + ": " + runErr.Error()
		}
		outcomes[it.Name] = out
	}
	return outcomes
}

func (s *packageTestState) outcome(pkgOutput string, wall time.Duration) reporter.Outcome {
	duration := wall
	if s.result != "" {
		duration = time.Duration(s.elapsed * float64(time.Second))
	}
	text := strings.TrimSpace(s.output.String())
	switch {
	case s.result == "":
		both := strings.TrimSpace(text + pkgOutput)
		return reporter.Outcome{Result: reporter.ResultError, Duration: duration, Failure: both, Output: both}
	case s.result == "skip":
		return reporter.Outcome{Result: reporter.ResultSkip, Duration: duration, Output: text}
	case s.result == "pass":
		return reporter.Outcome{Result: reporter.ResultPass, Duration: duration, Output: text}
	case s.panicked:
		return reporter.Outcome{Result: reporter.ResultError, Duration: duration, Failure: text, Output: text}
	default:
		return reporter.Outcome{Result: reporter.ResultFail, Duration: duration, Failure: text, Output: text}
	}
}

func (r Runner) command(ctx context.Context, args ...string) *exec.Cmd {
	bin := r.GoBin
	if bin == "" {
		bin = "go"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = r.Dir
	cmd.Env = append([]string(nil), r.Environ...)
	return cmd
}

var (
	okLine   = regexp.MustCompile(`^ok\s+(\S+)`)
	failLine = regexp.MustCompile(`^FAIL\s+(\S+)`)
	noTests  = regexp.MustCompile(`^\?\s+(\S+)\s+\[no test files\]`)
	testName = regexp.MustCompile(`^(Test|Example|Fuzz)\S*$`)
)

// ParseList reads the output of `go test -list '.*' <packages>`. For each package the names come
// first and a line `ok <package> <time>` closes the block; `FAIL <package> …` closes a block of
// failure text instead, and the package becomes one item that stands for the whole package, so a
// package that does not build is a reported error and never a silent absence. Benchmarks are not
// test items. A package without tests yields nothing.
func ParseList(output string) []reporter.Item {
	var items []reporter.Item
	var names, text []string
	sc := bufio.NewScanner(strings.NewReader(output))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case okLine.MatchString(line):
			pkg := okLine.FindStringSubmatch(line)[1]
			for _, n := range names {
				items = append(items, reporter.Item{Package: pkg, Name: n})
			}
			names, text = nil, nil
		case failLine.MatchString(line):
			pkg := failLine.FindStringSubmatch(line)[1]
			text = append(text, line)
			items = append(items, reporter.Item{Package: pkg, ListFailure: strings.TrimSpace(strings.Join(text, "\n"))})
			names, text = nil, nil
		case noTests.MatchString(line):
			names, text = nil, nil
		default:
			text = append(text, line)
			if testName.MatchString(line) {
				names = append(names, line)
			}
		}
	}
	return items
}

type testEvent struct {
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Output  string  `json:"Output"`
	Elapsed float64 `json:"Elapsed"`
}

// maxPackageOutputBytes bounds the retained output of each listed test and the
// package-level diagnostics. The reporter's log evidence has the same limit.
const maxPackageOutputBytes = 1 << 20

const outputTruncated = "\n[output truncated]"

type limitedOutput struct {
	text      bytes.Buffer
	truncated bool
}

func (o *limitedOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := maxPackageOutputBytes - o.text.Len() - len(outputTruncated)
	if remaining < 0 {
		remaining = 0
	}
	if len(p) > remaining {
		p = p[:remaining]
		o.truncated = true
	}
	_, _ = o.text.Write(p)
	return n, nil
}

func (o *limitedOutput) String() string {
	if o.truncated {
		return o.text.String() + outputTruncated
	}
	return o.text.String()
}

type packageTestState struct {
	started  bool
	result   string
	elapsed  float64
	output   limitedOutput
	panicked bool
}

// Classify turns the `go test -json` output of one `-run '^name$'` invocation into an outcome.
// The result of the item is the pass, fail or skip event of the test named name. The result is
// `error`, not `fail`, when the test panicked or produced no result at all (the package did not
// build, timed out or crashed): a failed assertion is a test saying no; those are the test not
// getting to say anything. Output of subtests is part of their parent's failure text.
// cutOff is true when the test was cut off before reaching a verdict (a timeout or a crash):
// such a test's reds are not a red set, and the whole side must be refused.
func Classify(name string, jsonOutput []byte, wall time.Duration) (outcome reporter.Outcome, cutOff bool) {
	var pkgOut []string
	var events []testEvent
	sc := bufio.NewScanner(bytes.NewReader(jsonOutput))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var ev testEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			pkgOut = append(pkgOut, sc.Text()) // a line that is not an event: build output of an older go command
			continue
		}
		if ev.Test == "" {
			if ev.Action == "output" {
				pkgOut = append(pkgOut, ev.Output)
			}
		} else {
			events = append(events, ev)
		}
	}
	return classifyEvents(name, events, pkgOut, wall)
}

func classifyEvents(name string, events []testEvent, pkgOut []string, wall time.Duration) (outcome reporter.Outcome, cutOff bool) {
	var testOut []string
	result, elapsed, haveElapsed := "", 0.0, false
	for _, ev := range events {
		switch {
		case ev.Test == name && (ev.Action == "pass" || ev.Action == "fail" || ev.Action == "skip"):
			result, elapsed, haveElapsed = ev.Action, ev.Elapsed, true
		case ev.Action == "output" && (ev.Test == name || strings.HasPrefix(ev.Test, name+"/")):
			testOut = append(testOut, ev.Output)
		}
	}
	duration := wall
	if haveElapsed {
		duration = time.Duration(elapsed * float64(time.Second))
	}
	text := strings.TrimSpace(strings.Join(testOut, ""))
	switch {
	case result == "":
		// No result event: a timeout or a crash. What the test itself printed (the panic and goroutine
		// dump of a timeout) is the cause, so it goes first, together with the package's output.
		cutOff = true
		both := strings.TrimSpace(strings.Join(append(testOut, pkgOut...), ""))
		return reporter.Outcome{Result: reporter.ResultError, Duration: duration, Failure: both, Output: both}, true
	case result == "skip":
		return reporter.Outcome{Result: reporter.ResultSkip, Duration: duration, Output: text}, false
	case result == "pass":
		return reporter.Outcome{Result: reporter.ResultPass, Duration: duration, Output: text}, false
	case panicked(testOut):
		return reporter.Outcome{Result: reporter.ResultError, Duration: duration, Failure: text, Output: text}, false
	default:
		return reporter.Outcome{Result: reporter.ResultFail, Duration: duration, Failure: text, Output: text}, false
	}
}

func panicked(output []string) bool {
	for _, chunk := range output {
		for _, line := range strings.Split(chunk, "\n") {
			if strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ") {
				return true
			}
		}
	}
	return false
}
