package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/saphan-ai/test-studio/adapters/go-test/gotest"
	"github.com/saphan-ai/test-studio/adapters/go-test/reporter"
	"github.com/saphan-ai/test-studio/conformance/junit"
)

// Exit codes, the same catalogue contract as go-build and go-vet.
const (
	ExitPass   = 0 // no new reds
	ExitFail   = 1 // the tip introduced reds
	ExitRunner = 2 // the runner itself could not run; the reason is named on stderr
)

// ReportName is the file the runner writes in the work directory.
const ReportName = "go-test-diff.junit.xml"

// GoTimeout bounds one invocation of the go command.
const GoTimeout = 15 * time.Minute

// runnerCase names the single error case of a report left by a runner that could not run.
const runnerCase = "runner"

// caseTime is the time attribute of every case: per-test timings are not part of the
// diff's verdict, so every case carries the fixed time the other catalogue runners use.
const caseTime = "0.000"

// mode selects which packages to check.
type mode int

const (
	modeTouched mode = iota // only packages whose files differ between base and tip
	modeAll                 // every package of the tip checkout
)

// redKey identifies a red: a test, in a package, by name and normalised failure text.
type redKey struct {
	pkg  string
	test string
}

// listed is the part of `go list -e -json` the runner reads.
type listed struct {
	ImportPath   string
	Dir          string
	GoFiles      []string
	TestGoFiles  []string
	XTestGoFiles []string
	// InvalidGoFiles are files go list could not use, e.g. a syntax error in the header.
	InvalidGoFiles []string
	Error          *struct{ Err string }
	DepsErrors     []struct {
		ImportStack []string
		Pos         string
		Err         string
	}
}

func (p listed) loadError() error {
	if p.Error != nil {
		return errors.New(p.Error.Err)
	}
	for _, e := range p.DepsErrors {
		if e.Err != "" {
			return errors.New(e.Err)
		}
	}
	return nil
}

func (p listed) hasGoFiles() bool {
	return len(p.GoFiles) > 0 || len(p.TestGoFiles) > 0 || len(p.XTestGoFiles) > 0
}

// checkable reports whether the package holds Go files at all, valid or not.
func (p listed) checkable() bool {
	return p.hasGoFiles() || len(p.InvalidGoFiles) > 0
}

// dirRel returns p.Dir relative to root ("." for the root package itself).
func (p listed) dirRel(root string) string {
	rel, _ := filepath.Rel(root, p.Dir)
	return rel
}

// packed holds one package's results on both sides.
type packed struct {
	base sideResult
	tip  sideResult
}

// sideResult holds one checkout's outcome for one package.
type sideResult struct {
	pkg      string
	outcomes map[redKey]reporter.Outcome
	cutOff   bool // any test on this side was cut off before reaching a verdict
}

// redCase is one new red the tip introduced.
type redCase struct {
	pkg      string
	test     string
	text     string // normalised failure text
	duration time.Duration
}

// diff runs the check over one base checkout and one tip checkout.
type diff struct {
	baseDir  string
	tipDir   string
	mode     mode
	parallel int
	junit    string
	stderr   io.Writer
}

// Run checks the packages and writes the JUnit report at junit. goArgs, when non-nil,
// are extra flags added to every go test invocation (tests use it to inject -timeout;
// the action itself never passes any).
func Run(baseDir, tipDir, packages string, parallel int, junit string, goArgs []string, stderr io.Writer) int {
	var m mode
	switch packages {
	case "touched":
		m = modeTouched
	case "all":
		m = modeAll
	default:
		return runnerFailure(stderr, junit, fmt.Errorf("-packages must be touched or all, got %q", packages))
	}
	if parallel <= 0 {
		return runnerFailure(stderr, junit, fmt.Errorf("-parallel must be positive, got %d", parallel))
	}
	if !filepath.IsAbs(baseDir) {
		if abs, err := filepath.Abs(baseDir); err == nil {
			baseDir = abs
		}
	}
	if !filepath.IsAbs(tipDir) {
		if abs, err := filepath.Abs(tipDir); err == nil {
			tipDir = abs
		}
	}
	d := &diff{baseDir: baseDir, tipDir: tipDir, mode: m, parallel: parallel, junit: junit, stderr: stderr}
	return d.run(goArgs)
}

func (d *diff) run(goArgs []string) int {
	ctx := context.Background()
	basePkgs, err := listPackages(ctx, d.baseDir)
	if err != nil {
		return runnerFailure(d.stderr, d.junit, fmt.Errorf("cannot list the packages of the base checkout %s, so its reds are unknown and nothing is diffed: %w", d.baseDir, err))
	}
	baseByPath := make(map[string]listed, len(basePkgs))
	for _, p := range basePkgs {
		baseByPath[p.ImportPath] = p
	}
	tipPkgs, err := listPackages(ctx, d.tipDir)
	if err != nil {
		return runnerFailure(d.stderr, d.junit, fmt.Errorf("cannot list the packages of the tip checkout %s: %w", d.tipDir, err))
	}
	var touched map[string]bool
	if d.mode == modeTouched {
		touched, err = touchedDirs(d.baseDir, d.tipDir, newInventory())
		if err != nil {
			return runnerFailure(d.stderr, d.junit, fmt.Errorf("cannot compare the base and tip checkouts: %w", err))
		}
	}
	// A package that fails to load (an unresolved import, say) cannot be listed or run: it
	// is a package-level red of its own, never skipped.
	var subjects, loadFailures []listed
	for _, p := range tipPkgs {
		if !p.checkable() || (d.mode == modeTouched && !touched[p.dirRel(d.tipDir)]) {
			continue
		}
		if p.loadError() != nil {
			loadFailures = append(loadFailures, p)
			continue
		}
		subjects = append(subjects, p)
	}
	if len(subjects)+len(loadFailures) == 0 {
		return runnerFailure(d.stderr, d.junit, errors.New("no package to check"))
	}

	results := d.loadFailureResults(basePkgs, loadFailures)
	baseCutOff := false
	tipCutOff := false

	jobs := make(chan listed, len(subjects))
	for _, p := range subjects {
		jobs <- p
	}
	close(jobs)
	var wg sync.WaitGroup
	var mu sync.Mutex
	workers := d.parallel
	if workers > len(subjects) {
		workers = len(subjects)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				base := sideResult{pkg: p.ImportPath, outcomes: map[redKey]reporter.Outcome{}}
				if _, exists := baseByPath[p.ImportPath]; exists {
					base = d.runSide(ctx, d.baseDir, p, goArgs)
				}
				item := packed{
					base: base,
					tip:  d.runSide(ctx, d.tipDir, p, goArgs),
				}
				mu.Lock()
				results[p.ImportPath] = item
				if item.base.cutOff {
					baseCutOff = true
				}
				if item.tip.cutOff {
					tipCutOff = true
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if baseCutOff || tipCutOff {
		var sides []string
		if baseCutOff {
			sides = append(sides, "base")
		}
		if tipCutOff {
			sides = append(sides, "tip")
		}
		return runnerFailure(d.stderr, d.junit, fmt.Errorf("refusing to diff: the %s side was cut off (a run was cut off by `go test -timeout`); its reds are not a red set", strings.Join(sides, " and ")))
	}

	// baseReds: every red of the base, by (package, test), with its normalised failure
	// text. A red is new exactly when no base red has the same (package, test) AND the
	// same normalised failure text.
	baseReds := map[redKey]string{}
	for _, item := range results {
		for key, out := range item.base.outcomes {
			if out.Result == reporter.ResultFail || out.Result == reporter.ResultError {
				baseReds[key] = normaliseFailure(out.Failure)
			}
		}
	}

	var newReds []redCase
	var carried []string
	for _, item := range results {
		for key, out := range item.tip.outcomes {
			if out.Result != reporter.ResultFail && out.Result != reporter.ResultError {
				continue
			}
			text := normaliseFailure(out.Failure)
			if baseText, ok := baseReds[key]; ok && baseText == text {
				carried = append(carried, fmt.Sprintf("%s.%s: %s", key.pkg, key.test, text))
				continue
			}
			newReds = append(newReds, redCase{
				pkg: key.pkg, test: key.test, text: text, duration: out.Duration,
			})
		}
	}
	sort.Slice(newReds, func(i, j int) bool {
		if newReds[i].pkg != newReds[j].pkg {
			return newReds[i].pkg < newReds[j].pkg
		}
		return newReds[i].test < newReds[j].test
	})
	sort.Strings(carried)

	s := junit.Suite{Name: "go-test-diff", Tests: len(newReds), Failures: len(newReds)}
	for _, c := range newReds {
		first, _, _ := strings.Cut(c.text, "\n")
		s.Cases = append(s.Cases, junit.Case{
			Name:    caseName(c.pkg, c.test),
			Time:    durationAttr(c.duration),
			Failure: &junit.Problem{Message: first, Text: c.text},
		})
	}
	if len(carried) > 0 {
		s.SystemOut = "carried-over reds (red at base and tip with identical normalised failure text, not new):\n" +
			strings.Join(carried, "\n") + "\n"
	}
	if err := junit.Write(d.junit, s); err != nil {
		fmt.Fprintf(d.stderr, "go-test-diff: cannot write %s: %v\n", d.junit, err)
		return ExitRunner
	}
	if len(newReds) > 0 {
		return ExitFail
	}
	return ExitPass
}

// loadFailureResults turns each tip package that fails to load into a package-level red
// (an error outcome with an empty test name). The base side holds the same red only when
// the package failed to load there too; the usual comparison then decides new or carried
// by the normalised text.
// The base listing was validated before either checkout was tested.
func (d *diff) loadFailureResults(basePkgs, failures []listed) map[string]packed {
	results := map[string]packed{}
	baseFailed := map[string]error{}
	for _, p := range basePkgs {
		if e := p.loadError(); e != nil {
			baseFailed[p.ImportPath] = e
		}
	}
	for _, p := range failures {
		key := redKey{pkg: p.ImportPath}
		item := packed{
			base: sideResult{pkg: p.ImportPath, outcomes: map[redKey]reporter.Outcome{}},
			tip: sideResult{pkg: p.ImportPath, outcomes: map[redKey]reporter.Outcome{
				key: {Result: reporter.ResultError, Failure: p.loadError().Error()},
			}},
		}
		if e, ok := baseFailed[p.ImportPath]; ok {
			item.base.outcomes[key] = reporter.Outcome{Result: reporter.ResultError, Failure: e.Error()}
		}
		results[p.ImportPath] = item
	}
	return results
}

// caseName names one case: package.test, or the package alone for a package-level
// failure (for example a package that does not compile).
func caseName(pkg, test string) string {
	if test == "" {
		return pkg
	}
	return pkg + "." + test
}

func durationAttr(d time.Duration) string {
	return fmt.Sprintf("%.3f", d.Seconds())
}

// runSide lists and runs every test of one package in one checkout.
func (d *diff) runSide(ctx context.Context, dir string, p listed, goArgs []string) sideResult {
	res := sideResult{pkg: p.ImportPath, outcomes: map[redKey]reporter.Outcome{}}
	items, err := listTests(ctx, dir, p.ImportPath, goArgs)
	if err != nil {
		// The other checkout may not contain this package: no information, no reds from
		// this side for this package.
		fmt.Fprintf(d.stderr, "go-test-diff: cannot list tests of %s in %s: %v; treating this side as having no items for it\n", p.ImportPath, dir, err)
		return res
	}
	for _, it := range items {
		key := redKey{pkg: it.Package, test: it.Name}
		if it.ListFailure != "" {
			// The package does not compile: one red naming the package.
			res.outcomes[key] = reporter.Outcome{Result: reporter.ResultError, Failure: it.ListFailure}
			continue
		}
		out, cutOff := runOneTest(ctx, dir, p.ImportPath, it, goArgs)
		res.outcomes[key] = out
		if cutOff {
			res.cutOff = true
		}
	}
	return res
}

// runOneTest runs one test in isolation (the gotest model: one `go test -json -count=1
// -run '^name$' invocation per test) and classifies its `go test -json` output with the
// gotest event model. cutOff is true when the test reached no verdict at all.
func runOneTest(ctx context.Context, dir, pkg string, it reporter.Item, goArgs []string) (reporter.Outcome, bool) {
	args := append([]string{"test", "-json", "-count=1", "-run", "^" + regexp.QuoteMeta(it.Name) + "$"}, goArgs...)
	args = append(args, pkg)
	start := time.Now()
	stdout, _, _, err := goCommand(ctx, dir, args...)
	if err != nil {
		out, _ := gotest.Classify(it.Name, stdout, time.Since(start))
		return out, true
	}
	return gotest.Classify(it.Name, stdout, time.Since(start))
}

// listTests lists the test items of one package, reusing the gotest event model and its
// parser: `go test -list .*` over the package.
func listTests(ctx context.Context, dir, pkg string, goArgs []string) ([]reporter.Item, error) {
	r := gotest.Runner{Dir: dir, Packages: []string{pkg}, GoArgs: goArgs}
	return r.List(ctx)
}

// listPackages lists the packages of one checkout with `go list -e -json`.
func listPackages(ctx context.Context, dir string) ([]listed, error) {
	stdout, stderr, exit, err := goCommand(ctx, dir, "list", "-e", "-json", "--", "./...")
	if err != nil {
		return nil, err
	}
	var pkgs []listed
	dec := json.NewDecoder(bytes.NewReader(stdout))
	for {
		var p listed
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("go list gave output that is not a package list (exit %d): %s", exit, firstLine(stdout))
		}
		pkgs = append(pkgs, p)
	}
	// A failed listing may print real records before the failure, or placeholder
	// records for the pattern. Neither is a complete package inventory.
	if exit != 0 {
		return nil, fmt.Errorf("go list exited %d in %s: %s", exit, dir, firstLine(stderr))
	}
	for _, p := range pkgs {
		if p.Dir == "" || p.ImportPath == "" {
			return nil, fmt.Errorf("go list gave an incomplete package record in %s: %s", dir, firstLine(stdout))
		}
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("go list gave no package records in %s", dir)
	}
	return pkgs, nil
}

// Bounds of the touched-package discovery. A tree beyond them is refused by name, never
// walked to its end.
const (
	// MaxInventoryEntries bounds the directory entries visited in one checkout.
	MaxInventoryEntries = 200000
	// MaxInventoryDepth bounds the directory depth below the checkout root.
	MaxInventoryDepth = 64
	// CompareChunk is the size of each of the two buffers a file comparison streams through.
	CompareChunk = 32 * 1024
	// DirBatch is the number of entries requested from a directory per read.
	DirBatch = 1024
)

// inventory carries the limits and the file seam of the touched-package discovery.
type inventory struct {
	maxEntries int
	maxDepth   int
	chunk      int
	batch      int // directory entries requested per read
	visited    int // entries visited over every walk, for the growth test
	open       func(path string) (io.ReadCloser, error)
	readDir    func(f *os.File, n int) ([]os.DirEntry, error)
}

func newInventory() *inventory {
	return &inventory{
		maxEntries: MaxInventoryEntries,
		maxDepth:   MaxInventoryDepth,
		chunk:      CompareChunk,
		batch:      DirBatch,
		open:       func(p string) (io.ReadCloser, error) { return os.Open(p) },
		readDir:    func(f *os.File, n int) ([]os.DirEntry, error) { return f.ReadDir(n) },
	}
}

// goFiles inventories the .go files under root as relative path -> size, skipping what
// `./...` skips (hidden and underscore directories, testdata, vendor, nested modules). It
// stops at the first entry beyond either bound.
func (in *inventory) goFiles(root string) (map[string]int64, error) {
	files := map[string]int64{}
	entries := 1 // the root itself
	in.visited++
	if err := in.walkDir(root, root, ".", &entries, files); err != nil {
		return files, err
	}
	return files, nil
}

// walkDir reads one directory in batches of in.batch entries, counting each entry before it
// accepts the next batch, so a directory of any width is refused after at most one batch
// beyond the bound. (filepath.WalkDir reads a whole directory first and cannot offer that.)
func (in *inventory) walkDir(root, dir, rel string, entries *int, files map[string]int64) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close() // read-only handle: a close error loses nothing
	for {
		batch, err := in.readDir(f, in.batch)
		for _, d := range batch {
			*entries++
			in.visited++
			if *entries > in.maxEntries {
				return fmt.Errorf("the checkout %s holds more than %d entries; touched-package discovery refuses a tree that large (use -packages all)", root, in.maxEntries)
			}
			childRel := filepath.Join(rel, d.Name())
			if rel == "." {
				childRel = d.Name()
			}
			if d.IsDir() {
				if depth := strings.Count(childRel, string(filepath.Separator)) + 1; depth > in.maxDepth {
					return fmt.Errorf("the checkout %s holds a directory deeper than %d levels (%s); touched-package discovery refuses it (use -packages all)", root, in.maxDepth, childRel)
				}
				name := d.Name()
				if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" {
					continue
				}
				path := filepath.Join(dir, name)
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					continue // a nested module is not part of `./...`
				}
				if err := in.walkDir(root, path, childRel, entries, files); err != nil {
					return err
				}
				continue
			}
			if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".go") {
				continue
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			files[childRel] = info.Size()
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// sameContent compares two files by streaming both through fixed-size chunks.
func (in *inventory) sameContent(a, b string) (bool, error) {
	fa, err := in.open(a)
	if err != nil {
		return false, err
	}
	defer fa.Close() // read-only handle: a close error loses nothing
	fb, err := in.open(b)
	if err != nil {
		return false, err
	}
	defer fb.Close() // read-only handle: a close error loses nothing
	ba, bb := make([]byte, in.chunk), make([]byte, in.chunk)
	for {
		na, errA := io.ReadFull(fa, ba)
		nb, errB := io.ReadFull(fb, bb)
		if na != nb || !bytes.Equal(ba[:na], bb[:nb]) {
			return false, nil
		}
		for _, e := range []error{errA, errB} {
			if e != nil && !errors.Is(e, io.EOF) && !errors.Is(e, io.ErrUnexpectedEOF) {
				return false, e
			}
		}
		if errA != nil || errB != nil {
			return errA != nil && errB != nil, nil
		}
	}
}

// touchedDirs returns the set of directories (relative to the tip root) whose own .go
// files differ between the two checkouts: a file changed, added on the tip, or deleted on
// the tip (present on the base only). It needs no git: it inventories both trees within
// the bounds above and compares same-sized files by streaming. That is what
// `packages: touched` can measure from the two directories the engine prepares.
func touchedDirs(baseDir, tipDir string, in *inventory) (map[string]bool, error) {
	tipFiles, err := in.goFiles(tipDir)
	if err != nil {
		return nil, err
	}
	baseFiles, err := in.goFiles(baseDir)
	if err != nil {
		return nil, err
	}
	touched := map[string]bool{}
	for rel, size := range tipFiles {
		dir := filepath.Dir(rel)
		if touched[dir] {
			continue
		}
		baseSize, onBase := baseFiles[rel]
		if !onBase || baseSize != size {
			touched[dir] = true
			continue
		}
		same, err := in.sameContent(filepath.Join(baseDir, rel), filepath.Join(tipDir, rel))
		if err != nil {
			return nil, err
		}
		if !same {
			touched[dir] = true
		}
	}
	for rel := range baseFiles {
		if _, onTip := tipFiles[rel]; !onTip {
			touched[filepath.Dir(rel)] = true
		}
	}
	return touched, nil
}

// goCommand runs one go command in dir with a bounded wall clock and returns its outputs
// and exit code. err is non-nil only when the command could not be run to an exit.
func goCommand(ctx context.Context, dir string, args ...string) ([]byte, []byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, GoTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	err := cmd.Run()
	switch {
	case err == nil:
		return stdoutBuf.Bytes(), stderrBuf.Bytes(), 0, nil
	case ctx.Err() != nil:
		return nil, nil, 0, fmt.Errorf("go %s did not finish within %s", args[0], GoTimeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return stdoutBuf.Bytes(), stderrBuf.Bytes(), exit.ExitCode(), nil
	}
	return nil, nil, 0, fmt.Errorf("cannot start go: %w", err)
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return s
}

// runnerFailure names the reason on stderr and still leaves a report holding one error
// case named runner, the way the other catalogue runners do.
func runnerFailure(stderr io.Writer, junitPath string, cause error) int {
	fmt.Fprintf(stderr, "go-test-diff: cannot run: %v\n", cause)
	s := junit.Suite{Name: "go-test-diff", Tests: 1, Errors: 1, Cases: []junit.Case{{
		Name: runnerCase, Time: caseTime, Error: &junit.Problem{Message: cause.Error(), Text: cause.Error()},
	}}}
	if err := junit.Write(junitPath, s); err != nil {
		fmt.Fprintf(stderr, "go-test-diff: cannot write %s: %v\n", junitPath, err)
	}
	return ExitRunner
}

// normaliseFailure strips what varies between runs of the same test and nothing else:
// temp-dir paths, goroutine ids, addresses like 0xc000…, timestamps, durations.
// Each rule has a test in diff_test.go. The negative control (law #27): a no-op
// normaliser makes a test with a varying address appear new.
var (
	reTempDir   = regexp.MustCompile(`/tmp/[^\s"'):;,]+`)
	reGoroutine = regexp.MustCompile(`goroutine \d+`)
	reAddress   = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	reTimestamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?`)
	reDuration  = regexp.MustCompile(`\d+\.?\d*(ns|us|µs|ms|s|m|h)`)
)

func normaliseFailure(text string) string {
	text = reTempDir.ReplaceAllString(text, "<temp-dir>")
	text = reGoroutine.ReplaceAllString(text, "goroutine <goroutine>")
	text = reAddress.ReplaceAllString(text, "<address>")
	text = reTimestamp.ReplaceAllString(text, "<timestamp>")
	text = reDuration.ReplaceAllString(text, "<duration>")
	return text
}
