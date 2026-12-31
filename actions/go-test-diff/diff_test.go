package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/saphan-ai/test-studio/conformance/junit"
)

func writeModule(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func runDiff(t *testing.T, baseDir, tipDir, mode string, parallel int, junitPath string, goArgs []string) (exit int, stderr string, s junit.Suite) {
	t.Helper()
	var errBuf bytes.Buffer
	exit = Run(baseDir, tipDir, mode, parallel, junitPath, goArgs, &errBuf)
	stderr = errBuf.String()
	if raw, err := os.ReadFile(junitPath); err == nil {
		if err := xml.Unmarshal(raw, &s); err != nil {
			t.Fatalf("the JUnit report does not parse: %v", err)
		}
	}
	return
}

func failedCases(s junit.Suite) []string {
	var out []string
	for _, c := range s.Cases {
		if c.Failure != nil || c.Error != nil {
			out = append(out, c.Name)
		}
	}
	return out
}

func fixture(t *testing.T, name string) (base, tip string) {
	t.Helper()
	return filepath.Join("testdata", name, "base"), filepath.Join("testdata", name, "tip")
}

func TestNormaliseFailureStripsOnlyWhatVaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"duration seconds", "fatal: after 1.197s", "fatal: after <duration>"},
		{"duration ms", "took 10ms", "took <duration>"},
		{"duration ns", "in 100ns", "in <duration>"},
		{"goroutine id", "goroutine 7 [running]:", "goroutine <goroutine> [running]:"},
		{"address", "ptr 0xc000123456 here", "ptr <address> here"},
		{"zero address", "at 0x0", "at <address>"},
		{"timestamp", "2026-11-10T10:00:00Z boom", "<timestamp> boom"},
		{"timestamp with offset", "2026-11-10T10:00:00.5+01:00", "<timestamp>"},
		{"temp dir", "wrote /tmp/TestX123/out", "wrote <temp-dir>"},
		{"all rules at once", "goroutine 7 [running]:\n\t0xc000123:\n2026-11-10T10:00:00Z\nafter 1s",
			"goroutine <goroutine> [running]:\n\t<address>:\n<timestamp>\nafter <duration>"},
		{"plain text untouched", "x_test.go:9: boom", "x_test.go:9: boom"},
		{"bare 0x is not an address", "just 0x", "just 0x"},
		{"a version number is not a duration", "go 1.26", "go 1.26"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := normaliseFailure(c.in); got != c.want {
				t.Fatalf("normaliseFailure(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestDiffTipAddsOneNewRed(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "newred")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, stderr, s := runDiff(t, base, tip, "touched", 4, junitPath, nil)
	if exit != ExitFail {
		t.Fatalf("exit %d, want %d; stderr: %s", exit, ExitFail, stderr)
	}
	if got := failedCases(s); len(got) != 1 || !strings.Contains(got[0], "TestNewFails") {
		t.Fatalf("failed cases = %v, want exactly one naming TestNewFails", got)
	}
	for _, c := range s.Cases {
		if c.Failure != nil && strings.Contains(c.Failure.Text, "new red") {
			return
		}
	}
	t.Fatal("no failed case carries the tip's failure text")
}

func TestDiffBlindSpotSameNameDifferentTextIsNew(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "blindspot")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, _, s := runDiff(t, base, tip, "touched", 4, junitPath, nil)
	if exit != ExitFail {
		t.Fatalf("exit %d, want %d: the blind spot (same name, different text) must be reported as new", exit, ExitFail)
	}
	if got := failedCases(s); len(got) != 1 || !strings.Contains(got[0], "TestX") {
		t.Fatalf("failed cases = %v, want exactly one naming TestX", got)
	}
}

func TestDiffCarriedOverRedIsNotFailed(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "carried")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, _, s := runDiff(t, base, tip, "touched", 4, junitPath, nil)
	if exit != ExitPass {
		t.Fatalf("exit %d, want %d: identical red after normalisation is carried over, not new", exit, ExitPass)
	}
	if got := failedCases(s); len(got) != 0 {
		t.Fatalf("failed cases = %v, want none", got)
	}
	if !strings.Contains(s.SystemOut, "TestX") || !strings.Contains(s.SystemOut, "<temp-dir>") || !strings.Contains(s.SystemOut, "<duration>") {
		t.Fatalf("system-out %q should list the carried-over red with its normalised text", s.SystemOut)
	}
}

func TestDiffTimeoutTipIsRefused(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "timeout-tip")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, stderr, s := runDiff(t, base, tip, "touched", 4, junitPath, []string{"-timeout=1s"})
	if exit != ExitRunner {
		t.Fatalf("exit %d, want %d; stderr: %s", exit, ExitRunner, stderr)
	}
	if !strings.Contains(stderr, "tip") {
		t.Fatalf("stderr %q must name the timed-out side", stderr)
	}
	if got := failedCases(s); len(got) != 1 || got[0] != runnerCase {
		t.Fatalf("failed cases = %v, want exactly the runner error case", got)
	}
}

func TestDiffTimeoutBothSidesNamesBoth(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "timeout-both")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, stderr, _ := runDiff(t, base, tip, "touched", 4, junitPath, []string{"-timeout=1s"})
	if exit != ExitRunner {
		t.Fatalf("exit %d, want %d; stderr: %s", exit, ExitRunner, stderr)
	}
	if !strings.Contains(stderr, "base") || !strings.Contains(stderr, "tip") {
		t.Fatalf("stderr %q must name both sides", stderr)
	}
}

func TestDiffCompileErrorTipOnly(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "compile")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, _, s := runDiff(t, base, tip, "touched", 4, junitPath, nil)
	if exit != ExitFail {
		t.Fatalf("exit %d, want %d", exit, ExitFail)
	}
	if got := failedCases(s); len(got) != 1 || !strings.HasSuffix(got[0], "/broken") {
		t.Fatalf("failed cases = %v, want exactly one naming the broken package", got)
	}
}

func TestDiffTouchedVsAll(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "selector")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, _, s := runDiff(t, base, tip, "touched", 4, junitPath, nil)
	if exit != ExitPass {
		t.Fatalf("touched: exit %d, want %d; the dependent package is untouched, so its red is not checked", exit, ExitPass)
	}
	if len(s.Cases) != 0 {
		t.Fatalf("touched: cases = %v, want none", s.Cases)
	}

	junitPath = filepath.Join(t.TempDir(), "report.xml")
	exit, _, s = runDiff(t, base, tip, "all", 4, junitPath, nil)
	if exit != ExitFail {
		t.Fatalf("all: exit %d, want %d; the dependent package's red is new", exit, ExitFail)
	}
	if got := failedCases(s); len(got) != 1 || !strings.Contains(got[0], "TestSum") {
		t.Fatalf("all: failed cases = %v, want exactly one naming TestSum", got)
	}
}

func TestDiffTipLoadErrorIsAPackageLevelNewRed(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"touched", "all"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			base, tip := fixture(t, "loaderr")
			junitPath := filepath.Join(t.TempDir(), "report.xml")
			exit, stderr, s := runDiff(t, base, tip, mode, 4, junitPath, nil)
			if exit != ExitFail {
				t.Fatalf("exit %d, want %d: a tip package with an unresolved import is a new red even beside a clean touched package; stderr: %s", exit, ExitFail, stderr)
			}
			if got := failedCases(s); len(got) != 1 || !strings.HasSuffix(got[0], "gtdloaderr/b") {
				t.Fatalf("failed cases = %v, want exactly one naming the package gtdloaderr/b", got)
			}
		})
	}
}

func TestDiffLoadErrorAtBaseAndTipIsCarried(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "loaderr-carried")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, stderr, s := runDiff(t, base, tip, "touched", 4, junitPath, nil)
	if exit != ExitPass {
		t.Fatalf("exit %d, want %d: the same load failure at base and tip is carried over; stderr: %s", exit, ExitPass, stderr)
	}
	if !strings.Contains(s.SystemOut, "gtdloaderr/b") {
		t.Fatalf("system-out %q should list the carried load failure of gtdloaderr/b", s.SystemOut)
	}
}

func TestDiffDeletionOnlyChangeChecksThePackage(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "deletion")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, stderr, s := runDiff(t, base, tip, "touched", 4, junitPath, nil)
	if exit != ExitFail {
		t.Fatalf("exit %d, want %d: a file deleted on the tip touches its package; stderr: %s", exit, ExitFail, stderr)
	}
	if got := failedCases(s); len(got) != 1 || !strings.HasSuffix(got[0], "gtddeletion/a") {
		t.Fatalf("failed cases = %v, want exactly one naming the package gtddeletion/a", got)
	}
}

func TestDiffAssertionThatMovedLinesIsANewRed(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "movedline")
	junitPath := filepath.Join(t.TempDir(), "report.xml")
	exit, stderr, s := runDiff(t, base, tip, "touched", 4, junitPath, nil)
	if exit != ExitFail {
		t.Fatalf("exit %d, want %d: source line numbers stay in the normalised text, so a moved assertion is new; stderr: %s", exit, ExitFail, stderr)
	}
	if got := failedCases(s); len(got) != 1 || !strings.Contains(got[0], "TestX") {
		t.Fatalf("failed cases = %v, want exactly one naming TestX", got)
	}
}

// readProbe counts the files a discovery opens and the largest buffer it hands to Read.
type readProbe struct {
	mu      sync.Mutex
	opened  int
	maxRead int
}

type probedFile struct {
	io.ReadCloser
	p *readProbe
}

func (f probedFile) Read(b []byte) (int, error) {
	f.p.mu.Lock()
	if len(b) > f.p.maxRead {
		f.p.maxRead = len(b)
	}
	f.p.mu.Unlock()
	return f.ReadCloser.Read(b)
}

func (p *readProbe) open(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.opened++
	p.mu.Unlock()
	return probedFile{ReadCloser: f, p: p}, nil
}

func writeFiles(t *testing.T, dir string, n int, size int) {
	t.Helper()
	body := bytes.Repeat([]byte("x"), size)
	for i := 0; i < n; i++ {
		path := filepath.Join(dir, fmt.Sprintf("d%d", i%40), fmt.Sprintf("f%d.go", i))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTouchedDiscoveryRefusesATreeLargerThanItsBound(t *testing.T) {
	t.Parallel()
	const bound, files = 60, 600
	tip, base := t.TempDir(), t.TempDir()
	writeFiles(t, tip, files, 8)
	probe := &readProbe{}
	in := newInventory()
	in.maxEntries = bound
	in.open = probe.open
	_, err := touchedDirs(base, tip, in)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("more than %d entries", bound)) {
		t.Fatalf("err = %v, want a refusal naming the bound of %d entries", err, bound)
	}
	if in.visited > bound+1 {
		t.Fatalf("visited %d entries of a %d-file tree with a bound of %d: the walk is not bounded", in.visited, files, bound)
	}
	if probe.opened != 0 {
		t.Fatalf("opened %d files after a refusal, want 0", probe.opened)
	}
}

func TestTouchedDiscoveryRefusesATreeDeeperThanItsBound(t *testing.T) {
	t.Parallel()
	tip, base := t.TempDir(), t.TempDir()
	deep := filepath.Join(tip, "a", "b", "c", "d", "e", "f")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := newInventory()
	in.maxDepth = 3
	if _, err := touchedDirs(base, tip, in); err == nil || !strings.Contains(err.Error(), "deeper than 3 levels") {
		t.Fatalf("err = %v, want a refusal naming the depth bound of 3", err)
	}
}

func TestTouchedDiscoveryStreamsFilesInFixedChunks(t *testing.T) {
	t.Parallel()
	const big = 4 << 20
	base, tip := t.TempDir(), t.TempDir()
	same := bytes.Repeat([]byte("a"), big)
	last := bytes.Repeat([]byte("a"), big)
	last[big-1] = 'b'
	files := map[string][]byte{
		"changed/f.go":   same, // differs from the base in the last byte only
		"unchanged/f.go": same,
		"resized/f.go":   []byte("package r\n"),
	}
	baseFiles := map[string][]byte{
		"changed/f.go":   last,
		"unchanged/f.go": same,
		"resized/f.go":   []byte("package r\n\n"),
	}
	for name, body := range files {
		writeModule(t, tip, map[string]string{name: string(body)})
	}
	for name, body := range baseFiles {
		writeModule(t, base, map[string]string{name: string(body)})
	}
	probe := &readProbe{}
	in := newInventory()
	in.open = probe.open
	touched, err := touchedDirs(base, tip, in)
	if err != nil {
		t.Fatal(err)
	}
	if !touched["changed"] || !touched["resized"] || touched["unchanged"] {
		t.Fatalf("touched = %v, want changed and resized, not unchanged", touched)
	}
	if probe.maxRead > in.chunk {
		t.Fatalf("a read was handed a %d-byte buffer for %d-byte files, want at most the fixed chunk of %d", probe.maxRead, big, in.chunk)
	}
	if probe.opened != 4 {
		t.Fatalf("opened %d files, want 4: two same-sized pairs; a size difference needs no open", probe.opened)
	}
}

func TestBuiltRunnerExitsWithTheContractCodes(t *testing.T) {
	t.Parallel()
	base, tip := fixture(t, "newred")
	var absErr error
	base, absErr = filepath.Abs(base)
	if absErr != nil {
		t.Fatal(absErr)
	}
	tip, absErr = filepath.Abs(tip)
	if absErr != nil {
		t.Fatal(absErr)
	}
	bin := filepath.Join(t.TempDir(), "go-test-diff")
	build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-buildid=", "-o", bin, ".")
	build.Dir = "."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("cannot build the runner: %v\n%s", err, out)
	}
	run := func(args ...string) (int, string) {
		var stderr bytes.Buffer
		cmd := exec.Command(bin, args...)
		cmd.Dir = t.TempDir()
		cmd.Stderr = &stderr
		err := cmd.Run()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return 0, stderr.String()
		default:
			if !errors.As(err, &exit) {
				t.Fatalf("cannot interpret run error: %v", err)
			}
			return exit.ExitCode(), stderr.String()
		}
	}
	if code, _ := run("-base-dir", base, "-tip-dir", tip); code != ExitFail {
		t.Fatalf("binary exit %d on a new red, want %d", code, ExitFail)
	}
	baseC, tipC := fixture(t, "carried")
	if baseC, absErr = filepath.Abs(baseC); absErr != nil {
		t.Fatal(absErr)
	}
	if tipC, absErr = filepath.Abs(tipC); absErr != nil {
		t.Fatal(absErr)
	}
	if code, _ := run("-base-dir", baseC, "-tip-dir", tipC); code != ExitPass {
		t.Fatalf("binary exit %d on carried-over reds, want %d", code, ExitPass)
	}
	junitPath := filepath.Join(t.TempDir(), "go-test-diff.junit.xml")
	if code, _ := run("-base-dir", base, "-tip-dir", tip, "-junit", junitPath); code != ExitFail {
		t.Fatalf("binary exit %d with explicit -junit, want %d", code, ExitFail)
	}
	if _, err := os.Stat(junitPath); err != nil {
		t.Fatalf("the binary left no JUnit report at %s: %v", junitPath, err)
	}
}

func TestDiffRefusesWhenTheBaseCannotBeListed(t *testing.T) {
	t.Parallel()
	_, tip := fixture(t, "loaderr")
	bases := map[string]func(t *testing.T) string{
		"missing": func(t *testing.T) string { return filepath.Join(t.TempDir(), "no-such-base") },
		// exists, holds no go.mod: go list cannot list it
		"no-module": func(t *testing.T) string { return t.TempDir() },
	}
	for name, mk := range bases {
		for _, mode := range []string{"touched", "all"} {
			t.Run(name+"-"+mode, func(t *testing.T) {
				t.Parallel()
				junitPath := filepath.Join(t.TempDir(), "report.xml")
				exit, stderr, s := runDiff(t, mk(t), tip, mode, 4, junitPath, nil)
				if exit != ExitRunner {
					t.Fatalf("exit %d, want %d: an unmeasured base must be refused, never diffed; stderr: %s", exit, ExitRunner, stderr)
				}
				for _, name := range failedCases(s) {
					if name != "runner" {
						t.Fatalf("case %q reported: nothing is diffed against an unmeasured base, only the runner refusal may be", name)
					}
				}
			})
		}
	}
}

func TestDiffRefusalNamesTheUnlistableBase(t *testing.T) {
	t.Parallel()
	_, tip := fixture(t, "loaderr")
	_, stderr, _ := runDiff(t, t.TempDir(), tip, "all", 4, filepath.Join(t.TempDir(), "report.xml"), nil)
	if !strings.Contains(stderr, "base checkout") {
		t.Fatalf("stderr %q should name the base checkout as the unmeasured side", stderr)
	}
}

func TestDiffRefusesUnlistableBaseBeforeComparingNormalTip(t *testing.T) {
	t.Parallel()
	_, tip := fixture(t, "newred")
	bases := map[string]func(*testing.T) string{
		"missing":   func(t *testing.T) string { return filepath.Join(t.TempDir(), "no-base") },
		"no-module": func(t *testing.T) string { return t.TempDir() },
	}
	for name, makeBase := range bases {
		for _, mode := range []string{"touched", "all"} {
			t.Run(name+"-"+mode, func(t *testing.T) {
				t.Parallel()
				exit, stderr, suite := runDiff(t, makeBase(t), tip, mode, 4, filepath.Join(t.TempDir(), "report.xml"), nil)
				if exit != ExitRunner {
					t.Fatalf("exit %d, want runner refusal %d; stderr: %s", exit, ExitRunner, stderr)
				}
				if !strings.Contains(stderr, "base checkout") {
					t.Fatalf("stderr %q does not name the base checkout", stderr)
				}
				if got := failedCases(suite); len(got) != 1 || got[0] != runnerCase {
					t.Fatalf("failed cases = %v, want only runner", got)
				}
			})
		}
	}
}

func TestListPackagesRefusesNonzeroExitWithPartialRecords(t *testing.T) {
	binDir := t.TempDir()
	goPath := filepath.Join(binDir, "go")
	program := "#!/bin/sh\n" +
		"printf '%s\\n' '{\"ImportPath\":\"example.invalid/partial\",\"Dir\":\"/partial\",\"GoFiles\":[\"x.go\"]}'\n" +
		"printf '%s\\n' 'listing stopped after partial output' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(goPath, []byte(program), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if pkgs, err := listPackages(t.Context(), t.TempDir()); err == nil {
		t.Fatalf("accepted partial package records after nonzero go list exit: %v", pkgs)
	}
}

func TestInventoryDefaultReadsWideDirectoryInBoundedBatches(t *testing.T) {
	t.Parallel()
	const bound, files, maxDefaultBatch = 11, 97, 2048
	tip, base := t.TempDir(), t.TempDir()
	for i := 0; i < files; i++ {
		if err := os.WriteFile(filepath.Join(tip, fmt.Sprintf("f%d.go", i)), []byte("package x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	probe := &dirProbe{}
	in := newInventory()
	in.maxEntries = bound
	in.readDir = probe.read
	_, err := touchedDirs(base, tip, in)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("more than %d entries", bound)) {
		t.Fatalf("err = %v, want bound refusal", err)
	}
	if probe.unbound != 0 || probe.maxAsked <= 0 || probe.maxAsked > maxDefaultBatch {
		t.Fatalf("default asked for %d entries with %d unbounded reads, want positive requests at most %d", probe.maxAsked, probe.unbound, maxDefaultBatch)
	}
	if probe.returned > bound+maxDefaultBatch {
		t.Fatalf("default returned %d entries with bound %d and maximum allowed default batch %d", probe.returned, bound, maxDefaultBatch)
	}
}

// dirProbe records every directory read the inventory makes.
type dirProbe struct {
	mu       sync.Mutex
	maxAsked int // the largest n handed to a read
	unbound  int // reads that asked for the whole directory (n <= 0)
	returned int // entries handed back over every read
}

func (p *dirProbe) read(f *os.File, n int) ([]os.DirEntry, error) {
	p.mu.Lock()
	if n <= 0 {
		p.unbound++
	} else if n > p.maxAsked {
		p.maxAsked = n
	}
	p.mu.Unlock()
	ents, err := f.ReadDir(n)
	p.mu.Lock()
	p.returned += len(ents)
	p.mu.Unlock()
	return ents, err
}

func TestTouchedDiscoveryReadsAWideDirectoryInBoundedBatches(t *testing.T) {
	t.Parallel()
	const bound, batch, files = 50, 8, 400
	tip, base := t.TempDir(), t.TempDir()
	for i := 0; i < files; i++ {
		if err := os.WriteFile(filepath.Join(tip, fmt.Sprintf("f%d.go", i)), []byte("package x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	probe := &dirProbe{}
	in := newInventory()
	in.maxEntries = bound
	in.batch = batch
	in.readDir = probe.read
	_, err := touchedDirs(base, tip, in)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("more than %d entries", bound)) {
		t.Fatalf("err = %v, want a refusal naming the bound of %d entries", err, bound)
	}
	if probe.returned == 0 || probe.maxAsked == 0 {
		t.Fatalf("the directory was not read through the read seam (returned %d entries, asked for %d): the bound is not observed", probe.returned, probe.maxAsked)
	}
	if probe.unbound != 0 || probe.maxAsked > batch {
		t.Fatalf("directory read asked for %d at most with %d unbounded reads, want every read bounded by %d", probe.maxAsked, probe.unbound, batch)
	}
	if probe.returned > bound+batch {
		t.Fatalf("read %d entries of a %d-entry directory with a bound of %d and a batch of %d: the bound did not stop the read", probe.returned, files, bound, batch)
	}
}
