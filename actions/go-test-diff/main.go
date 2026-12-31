// Command go-test-diff is the catalogue runner of the go-test-diff action: it runs
// `go test -json` on a BASE checkout and a TIP checkout of the same repository and
// reports, as JUnit, only the reds the tip introduced. A red is identified by its test
// name AND its normalised failure text, so a test that was already red at the base but
// fails differently on the tip is reported as new (the advisor's 9 Nov blind spot:
// comparing by test name only passed a tip whose already-red test failed for a new
// reason). Base reds the tip leaves unchanged are never reported as failed; they are
// listed in the report's system-out as carried-over reds, so every red is classified
// and none is dropped.
// Exit 0: no new reds. Exit 1: the tip introduced reds. Exit 2: the runner itself
// could not run (the reason is named on stderr, and the report still holds one error
// case); a side cut off by `go test -timeout` is refused this way, never diffed.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

func main() { os.Exit(Main(os.Args[1:], os.Stderr)) }

// Main parses the action's arguments and runs the diff.
// Flags: -base-dir and -tip-dir (required checkout directories), -packages
// (touched|all, default touched), -parallel (default 4), -junit (the report path,
// default go-test-diff.junit.xml).
func Main(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("go-test-diff", flag.ContinueOnError)
	fs.Usage = func() {}
	base := fs.String("base-dir", "", "the base checkout directory; go test -json runs here")
	tip := fs.String("tip-dir", "", "the tip checkout directory; go test -json runs here")
	packages := fs.String("packages", "touched", "which packages to check: touched (packages whose files differ between base and tip) or all")
	parallel := fs.Int("parallel", 4, "how many package runs execute at once")
	junit := fs.String("junit", ReportName, "path of the JUnit report, relative to the job's work directory")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "go-test-diff: cannot run: %v\n", err)
		return ExitRunner
	}
	if *base == "" || *tip == "" {
		fmt.Fprintf(stderr, "go-test-diff: cannot run: -base-dir and -tip-dir are required\n")
		return ExitRunner
	}
	if *packages != "touched" && *packages != "all" {
		fmt.Fprintf(stderr, "go-test-diff: cannot run: -packages must be touched or all, got %q\n", *packages)
		return ExitRunner
	}
	if *parallel <= 0 {
		fmt.Fprintf(stderr, "go-test-diff: cannot run: -parallel must be positive, got %d\n", *parallel)
		return ExitRunner
	}
	return Run(*base, *tip, *packages, *parallel, *junit, nil, stderr)
}
