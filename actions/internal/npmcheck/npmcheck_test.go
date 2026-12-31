package npmcheck

import (
	"bytes"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/saphan-ai/test-studio/conformance/junit"
)

// writeFixture lays a throwaway fixture out in a temporary directory and returns it.
func writeFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const (
	cleanPkg = `{
  "name": "ci-clean",
  "version": "1.0.0",
  "private": true
}
`

	cleanLock = `{
  "name": "ci-clean",
  "version": "1.0.0",
  "lockfileVersion": 3,
  "requires": {},
  "packages": {
    "": {
      "name": "ci-clean",
      "version": "1.0.0"
    }
  }
}
`

	missingPkg = `{
  "name": "ci-missing",
  "version": "1.0.0",
  "private": true,
  "dependencies": {
    "nosuch-package": "1.0.0"
  }
}
`

	missingLock = `{
  "name": "ci-missing",
  "version": "1.0.0",
  "lockfileVersion": 3,
  "requires": {
    "nosuch-package": "1.0.0"
  },
  "packages": {
    "": {
      "name": "ci-missing",
      "version": "1.0.0",
      "dependencies": {
        "nosuch-package": "1.0.0"
      }
    },
    "node_modules/nosuch-package": {
      "version": "1.0.0",
      "resolved": "https://registry.npmjs.org/nosuch-package/-/nosuch-package-1.0.0.tgz",
      "integrity": "sha512-notcached"
    }
  }
}
`

	brokenThing = `export const answer: number = "not a number";
`

	failingTest = `throw new Error("the failing test");
`

	staleDist = "stale dist content\n"
)

// readSuite reads the JUnit report a run left in dir.
func readSuite(t *testing.T, dir, name string) junit.Suite {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("the run left no JUnit report: %v", err)
	}
	var s junit.Suite
	if err := xml.Unmarshal(raw, &s); err != nil {
		t.Fatalf("the JUnit report does not parse: %v", err)
	}
	return s
}

// outcomes maps each case name to true when it failed.
func outcomes(s junit.Suite) map[string]bool {
	m := map[string]bool{}
	for _, c := range s.Cases {
		m[c.Name] = c.Failure != nil || c.Error != nil
	}
	return m
}

func caseNames(s junit.Suite) []string {
	names := make([]string, 0, len(s.Cases))
	for _, c := range s.Cases {
		names = append(names, c.Name)
	}
	return names
}

// copyFixture lays a fresh copy of the committed npm-checks fixture out in a temporary directory
// and installs it from its lockfile with the network off and an empty cache, as a user's checkout
// would be installed. The fixture commits no node_modules: its only dependency is the local
// stand-in compiler in stub-tsc, so the install needs no cache and works on any OS.
func copyFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, filepath.Join("..", "..", "..", "conformance", "testdata", "tool-fixtures", "npm-checks"), dir)
	install := exec.Command("npm", "ci", "--offline")
	install.Dir = dir
	install.Env = append(os.Environ(), "npm_config_cache="+t.TempDir())
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("npm ci --offline on the fixture with an empty cache: %v\n%s", err, out)
	}
	return dir
}

// TestCiCleanPasses reproduces the clean half of M17 for npm-ci-offline: no dependencies, the
// lockfile matches, the network is off, exit 0.
func TestCiCleanPasses(t *testing.T) {
	t.Parallel()
	dir := writeFixture(t, map[string]string{"package.json": cleanPkg, "package-lock.json": cleanLock})
	var stderr bytes.Buffer
	if code := Run(Ci, dir, nil, &stderr); code != ExitPass {
		t.Fatalf("exit %d on a clean lockfile, want %d; stderr: %s", code, ExitPass, stderr.String())
	}
	s := readSuite(t, dir, Ci.ID+".junit.xml")
	if len(s.Cases) != 1 || s.Cases[0].Name != "npm ci" || s.Cases[0].Failure != nil || s.Cases[0].Error != nil {
		t.Fatalf("cases = %v, want one passing case named npm ci", caseNames(s))
	}
}

// TestCiRefusesMissingPackageOffline reproduces the negative control: the lockfile names a
// package that is absent from the cache, the network is off, and the runner refuses by name
// with exit 2 and no network call.
func TestCiRefusesMissingPackageOffline(t *testing.T) {
	t.Parallel()
	dir := writeFixture(t, map[string]string{"package.json": missingPkg, "package-lock.json": missingLock})
	var stderr bytes.Buffer
	if code := Run(Ci, dir, nil, &stderr); code != ExitRunner {
		t.Fatalf("exit %d on a missing package, want %d; stderr: %s", code, ExitRunner, stderr.String())
	}
	s := readSuite(t, dir, Ci.ID+".junit.xml")
	if len(s.Cases) != 1 || s.Cases[0].Name != "nosuch-package" || s.Cases[0].Error == nil {
		t.Fatalf("cases = %v, want exactly one error case named nosuch-package", caseNames(s))
	}
}

// TestTypecheckFailsOnTypeError is red: a source file with one type error yields exactly one
// failed case naming that file.
func TestTypecheckFailsOnTypeError(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "src", "thing.ts"), []byte(brokenThing), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := Run(Typecheck, dir, nil, &stderr); code != ExitFail {
		t.Fatalf("exit %d on a type error, want %d; stderr: %s", code, ExitFail, stderr.String())
	}
	s := readSuite(t, dir, Typecheck.ID+".junit.xml")
	got := outcomes(s)
	if len(got) != 1 || !got["src/thing.ts"] {
		t.Fatalf("cases = %v, want exactly one failed case: src/thing.ts", got)
	}
	for _, c := range s.Cases {
		if c.Name == "src/thing.ts" && !strings.Contains(c.Failure.Text, "TS2322") {
			t.Fatalf("the failed case does not carry the compiler output: %q", c.Failure.Text)
		}
	}
	if s.Failures != 1 || s.Tests != 1 {
		t.Fatalf("suite counts tests=%d failures=%d, want 1 and 1", s.Tests, s.Failures)
	}
}

// TestTypecheckPassesOnClean is green: a clean fixture exits 0.
func TestTypecheckPassesOnClean(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t)
	var stderr bytes.Buffer
	if code := Run(Typecheck, dir, nil, &stderr); code != ExitPass {
		t.Fatalf("exit %d on a clean fixture, want %d; stderr: %s", code, ExitPass, stderr.String())
	}
	s := readSuite(t, dir, Typecheck.ID+".junit.xml")
	if len(s.Cases) != 1 || s.Cases[0].Name != "tsc --noEmit" || s.Cases[0].Failure != nil || s.Cases[0].Error != nil {
		t.Fatalf("cases = %v, want one passing case named tsc --noEmit", caseNames(s))
	}
}

// TestTestFailsOnFailingTest is red: the project's test script fails and the case names it.
func TestTestFailsOnFailingTest(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "tests", "run.js"), []byte(failingTest), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(Test, dir, nil, &bytes.Buffer{}); code != ExitFail {
		t.Fatalf("exit %d, want %d", code, ExitFail)
	}
	s := readSuite(t, dir, Test.ID+".junit.xml")
	got := outcomes(s)
	if len(got) != 1 || !got["tests/run.js"] {
		t.Fatalf("cases = %v, want exactly one failed case: tests/run.js", got)
	}
	if s.Failures != 1 || s.Tests != 1 {
		t.Fatalf("suite counts tests=%d failures=%d, want 1 and 1", s.Tests, s.Failures)
	}
}

// TestTestPassesOnClean is green: the project's test script passes.
func TestTestPassesOnClean(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t)
	if code := Run(Test, dir, nil, &bytes.Buffer{}); code != ExitPass {
		t.Fatalf("exit %d on a clean fixture, want %d", code, ExitPass)
	}
	s := readSuite(t, dir, Test.ID+".junit.xml")
	if len(s.Cases) != 1 || s.Cases[0].Name != "tests/run.js" || s.Cases[0].Failure != nil || s.Cases[0].Error != nil {
		t.Fatalf("cases = %v, want one passing case named tests/run.js", caseNames(s))
	}
}

// TestDistFailsOnStaleDist is red: a stale committed dist/ file yields exactly one failed case
// naming that file.
func TestDistFailsOnStaleDist(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "dist", "thing.js"), []byte(staleDist), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(Dist, dir, nil, &bytes.Buffer{}); code != ExitFail {
		t.Fatalf("exit %d on a stale dist, want %d", code, ExitFail)
	}
	s := readSuite(t, dir, Dist.ID+".junit.xml")
	got := outcomes(s)
	if len(got) != 1 || !got["dist/thing.js"] {
		t.Fatalf("cases = %v, want exactly one failed case: dist/thing.js", got)
	}
	if s.Failures != 1 || s.Tests != 1 {
		t.Fatalf("suite counts tests=%d failures=%d, want 1 and 1", s.Tests, s.Failures)
	}
}

// TestDistPassesOnClean is green: rebuilt dist matches the committed dist.
func TestDistPassesOnClean(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t)
	if code := Run(Dist, dir, nil, &bytes.Buffer{}); code != ExitPass {
		t.Fatalf("exit %d on a clean fixture, want %d", code, ExitPass)
	}
	s := readSuite(t, dir, Dist.ID+".junit.xml")
	got := outcomes(s)
	if len(got) != 1 || got["dist/thing.js"] {
		t.Fatalf("cases = %v, want exactly one passing case: dist/thing.js", got)
	}
	if s.Failures != 0 || s.Tests != 1 {
		t.Fatalf("suite counts tests=%d failures=%d, want 1 and 0", s.Tests, s.Failures)
	}
}

// copyTree copies the regular files of src into dst.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(src, path)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, rel)), 0o700); err != nil {
				return err
			}
			return os.Symlink(target, filepath.Join(dst, rel))
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		return os.WriteFile(target, body, 0o755)
	})
	if err != nil {
		t.Fatal(err)
	}
}
