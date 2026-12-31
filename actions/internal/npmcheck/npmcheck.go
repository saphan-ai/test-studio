// Package npmcheck is the shared body of the npm catalogue runners. A runner runs one npm check
// in the work directory and always leaves a JUnit report whose cases are what it checked.
//
// Exit codes: 0 every case passed, 1 a case failed, 2 the runner itself could not run (the reason
// is named on stderr, and the report then holds one error case).
package npmcheck

import (
	"bufio"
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
	"time"

	"github.com/saphan-ai/test-studio/conformance/junit"
)

const (
	ExitPass   = 0
	ExitFail   = 1
	ExitRunner = 2
)

const (
	// CheckTimeout bounds one invocation of an external command: every command in this order
	// stays under two minutes of wall time.
	CheckTimeout = 2 * time.Minute
	// MaxFailureText bounds the failure text one case carries, in bytes.
	MaxFailureText = 64 * 1024
	// runnerCase names the single error case of a report left by a runner that could not run.
	runnerCase = "runner"
	// caseTime is the time attribute of every case: the external commands report no per-case time.
	caseTime = "0.000"
)

// Kind is one catalogue runner: its id (the action's directory name, the report's base name and
// the JUnit suite name), and how its output is turned into JUnit cases. The command each kind
// runs is baked into its exec closure.
type Kind struct {
	// ID is the catalogue runner id, also the report's base name and the suite name.
	ID string
	// whole runs the check end to end and returns its cases and exit code; when nil, exec and
	// judge are used instead.
	whole func(workDir string, extra []string) ([]junit.Case, int)
	// exec runs the npm command in workDir and returns combined output, exit code, and an error
	// only when the command itself could not be run (not found, timeout).
	exec func(workDir string, extra []string) ([]byte, int, error)
	// judge turns combined output and exit code into cases.
	judge func(workDir string, combined []byte, exit int) []junit.Case
}

// Run executes kind in workDir, writes the JUnit report at <id>.junit.xml there and returns the
// contract exit code.
func Run(kind Kind, workDir string, extra []string, stderr io.Writer) int {
	var cases []junit.Case
	var code int
	if kind.whole != nil {
		cases, code = kind.whole(workDir, extra)
	} else {
		combined, exit, err := kind.exec(workDir, extra)
		if err != nil {
			return runnerFailure(kind, workDir, err, stderr)
		}
		cases = kind.judge(workDir, combined, exit)
		code = ExitPass
		for _, c := range cases {
			if c.Error != nil {
				code = ExitRunner
			} else if c.Failure != nil && code == ExitPass {
				code = ExitFail
			}
		}
	}
	s := junit.Suite{Name: kind.ID, Tests: len(cases), Cases: cases}
	for _, c := range cases {
		if c.Failure != nil {
			s.Failures++
		}
		if c.Error != nil {
			s.Errors++
		}
	}
	if err := junit.Write(filepath.Join(workDir, kind.ID+".junit.xml"), s); err != nil {
		fmt.Fprintf(stderr, "%s: cannot write %s: %v\n", kind.ID, kind.ID+".junit.xml", err)
		return ExitRunner
	}
	return code
}

// runnerFailure names the reason on stderr and still leaves a report holding one error case.
func runnerFailure(kind Kind, workDir string, cause error, stderr io.Writer) int {
	fmt.Fprintf(stderr, "%s: cannot run: %v\n", kind.ID, cause)
	s := junit.Suite{Name: kind.ID, Tests: 1, Errors: 1, Cases: []junit.Case{{
		Name: runnerCase, Time: caseTime, Error: &junit.Problem{Message: cause.Error(), Text: cause.Error()},
	}}}
	if err := junit.Write(filepath.Join(workDir, kind.ID+".junit.xml"), s); err != nil {
		fmt.Fprintf(stderr, "%s: cannot write %s: %v\n", kind.ID, kind.ID+".junit.xml", err)
	}
	return ExitRunner
}

// npmRun runs "npm <cmd...>" with env added to the environment in workDir and returns combined
// output, exit code, and an error only when the command itself could not be run (not found,
// timeout).
func npmRun(cmd []string, env []string, workDir string, extra []string) ([]byte, int, error) {
	args := append([]string{}, cmd...)
	args = append(args, extra...)
	ctx, cancel := context.WithTimeout(context.Background(), CheckTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, "npm", args...)
	command.Dir = workDir
	command.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	command.Stdout = &out
	command.Stderr = &out
	err := command.Run()
	if err == nil {
		return out.Bytes(), 0, nil
	}
	if ctx.Err() != nil {
		return nil, 0, fmt.Errorf("npm %s did not finish within %s", strings.Join(cmd, " "), CheckTimeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out.Bytes(), exit.ExitCode(), nil
	}
	return nil, 0, fmt.Errorf("cannot start npm: %w", err)
}

// Ci is the npm-ci-offline runner: install from the lockfile with the network off.
var Ci = Kind{
	ID: "npm-ci-offline",
	exec: func(workDir string, extra []string) ([]byte, int, error) {
		return npmRun([]string{"ci", "--offline"}, []string{"npm_config_offline=true"}, workDir, extra)
	},
	judge: judgeCi,
}

// ciPackageRx extracts the package the registry would not serve from the cache from npm's refusal.
var ciPackageRx = regexp.MustCompile(`registry\.npmjs\.org/([^/]+)/-`)

func judgeCi(workDir string, combined []byte, exit int) []junit.Case {
	if exit == 0 {
		return []junit.Case{{Name: "npm ci", Time: caseTime}}
	}
	name := "npm ci"
	if m := ciPackageRx.FindSubmatch(combined); m != nil {
		name = string(m[1])
	}
	cause := strings.TrimSpace(string(combined))
	if cause == "" {
		cause = fmt.Sprintf("npm ci exited %d", exit)
	}
	return []junit.Case{{Name: name, Time: caseTime, Error: &junit.Problem{Message: "npm ci refused by name", Text: cause}}}
}

// Typecheck is the npm-typecheck runner: tsc --noEmit of the project's own config.
var Typecheck = Kind{
	ID: "npm-typecheck",
	exec: func(workDir string, extra []string) ([]byte, int, error) {
		return npmRun([]string{"exec", "--", "tsc", "--noEmit"}, nil, workDir, extra)
	},
	judge: judgeTypecheck,
}

var tscErrorRx = regexp.MustCompile(`^([^\s(]+)\s*\(\d+,\d+\):\s*error\s+(TS\d+):\s*(.*)$`)

func judgeTypecheck(workDir string, combined []byte, exit int) []junit.Case {
	byFile := map[string]string{}
	var order []string
	scan := bufio.NewScanner(bytes.NewReader(combined))
	for scan.Scan() {
		line := scan.Text()
		m := tscErrorRx.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		file := strings.TrimSpace(m[1])
		msg := strings.TrimSpace(m[2] + ": " + m[3])
		if _, ok := byFile[file]; !ok {
			order = append(order, file)
			byFile[file] = msg
		} else {
			byFile[file] += "\n" + msg
		}
	}
	if len(byFile) > 0 {
		cases := make([]junit.Case, 0, len(order))
		for _, file := range order {
			text := byFile[file]
			if len(text) > MaxFailureText {
				text = text[:MaxFailureText] + "\n[output cut at the runner's size limit]"
			}
			first, _, _ := strings.Cut(text, "\n")
			cases = append(cases, junit.Case{Name: file, Time: caseTime, Failure: &junit.Problem{Message: first, Text: text}})
		}
		return cases
	}
	if exit == 0 {
		return []junit.Case{{Name: "tsc --noEmit", Time: caseTime}}
	}
	return []junit.Case{{Name: "tsc", Time: caseTime, Error: &junit.Problem{Message: "tsc did not run cleanly", Text: strings.TrimSpace(string(combined))}}}
}

// Test is the npm-test runner: the project's test script, turned into one JUnit case.
var Test = Kind{
	ID: "npm-test",
	exec: func(workDir string, extra []string) ([]byte, int, error) {
		return npmRun([]string{"test"}, nil, workDir, extra)
	},
	judge: judgeTest,
}

func judgeTest(workDir string, combined []byte, exit int) []junit.Case {
	name := testScriptFile(workDir)
	if exit == 0 {
		return []junit.Case{{Name: name, Time: caseTime}}
	}
	text := strings.TrimSpace(string(combined))
	if text == "" {
		text = fmt.Sprintf("npm test exited %d", exit)
	}
	first, _, _ := strings.Cut(text, "\n")
	return []junit.Case{{Name: name, Time: caseTime, Failure: &junit.Problem{Message: first, Text: text}}}
}

// testScriptFile reads package.json's "test" script and returns the file it runs, so the case
// names the test rather than the check. Falls back to "npm test" when it cannot be read.
func testScriptFile(workDir string) string {
	raw, err := os.ReadFile(filepath.Join(workDir, "package.json"))
	if err != nil {
		return "npm test"
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return "npm test"
	}
	script, ok := pkg.Scripts["test"]
	if !ok {
		return "npm test"
	}
	name := "npm test"
	for _, tok := range strings.Fields(script) {
		if !strings.HasPrefix(tok, "-") {
			name = tok
		}
	}
	return name
}

// Dist is the npm-check-dist runner: rebuild and compare with the committed dist/.
var Dist = Kind{
	ID:    "npm-check-dist",
	whole: wholeDist,
}

func wholeDist(workDir string, extra []string) ([]junit.Case, int) {
	committed, err := snapshotDist(workDir)
	if err != nil {
		return distRunnerFailure("cannot snapshot committed dist: " + err.Error())
	}
	if _, exit, err := npmRun([]string{"run", "build"}, nil, workDir, extra); err != nil {
		return distRunnerFailure(fmt.Sprintf("cannot run npm run build: %v", err))
	} else if exit != 0 {
		return distRunnerFailure(fmt.Sprintf("npm run build exited %d", exit))
	}
	rebuilt, err := snapshotDist(workDir)
	if err != nil {
		return distRunnerFailure("cannot read rebuilt dist: " + err.Error())
	}
	order := make([]string, 0, len(committed))
	for name := range committed {
		order = append(order, name)
	}
	sort.Strings(order)
	seen := map[string]bool{}
	cases := make([]junit.Case, 0, len(committed)+len(rebuilt))
	failed := false
	for _, name := range order {
		seen[name] = true
		rebuiltFile, ok := rebuilt[name]
		if !ok {
			cases = append(cases, failCase(name, "committed dist file missing after rebuild"))
			failed = true
			continue
		}
		if !bytes.Equal(committed[name], rebuiltFile) {
			cases = append(cases, failCase(name, fmt.Sprintf("dist file differs from the committed copy (committed %d bytes, rebuilt %d bytes)", len(committed[name]), len(rebuiltFile))))
			failed = true
			continue
		}
		cases = append(cases, passCase(name))
	}
	for name := range rebuilt {
		if !seen[name] {
			cases = append(cases, failCase(name, "rebuilt dist file not in the committed dist"))
			failed = true
		}
	}
	code := ExitPass
	if failed {
		code = ExitFail
	}
	return cases, code
}

func distRunnerFailure(text string) ([]junit.Case, int) {
	return []junit.Case{{Name: runnerCase, Time: caseTime, Error: &junit.Problem{Message: "npm-check-dist cannot run", Text: text}}}, ExitRunner
}

// snapshotDist reads every file of the committed dist/ and returns it by relative name.
func snapshotDist(workDir string) (map[string][]byte, error) {
	dir := filepath.Join(workDir, "dist")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		out["dist/"+e.Name()] = data
	}
	return out, nil
}

func passCase(name string) junit.Case {
	return junit.Case{Name: name, Time: caseTime}
}

func failCase(name, text string) junit.Case {
	first, _, _ := strings.Cut(text, "\n")
	return junit.Case{Name: name, Time: caseTime, Failure: &junit.Problem{Message: first, Text: text}}
}
