package reporter_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/saphan-ai/test-studio/adapters/go-test/reporter"
)

const delayed = `{"sample-http":{"delay_ms":5}}`

// scenariosFor is a file that is accepted: one entry per named test of sampleRunner's package.
func scenariosFor(mock string, tests ...string) string {
	out := `{"scenarios":[`
	for i, name := range tests {
		if i > 0 {
			out += ","
		}
		out += `{"test":"example.test/p.` + name + `","scenario":{"mock":"` + mock + `","settings":{"delay_ms":5}}}`
	}
	return out + `]}`
}

func writeScenarios(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mock-scenarios.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// runScenarios runs the adapter with a scenarios file, in a leg when the core is a leg's.
func runScenarios(t *testing.T, core *fakeCore, runner reporter.Runner, cfg reporter.Config) outcome {
	t.Helper()
	environ := []string{"TESTS_CORE_URL=" + coreURL}
	if core.leg {
		environ = append(environ, "MOCKS_RUN_ID="+legRunID, "MOCKS_RUN_TOKEN="+legToken)
	}
	var stdout, stderr bytes.Buffer
	cfg.Environ, cfg.Runner, cfg.Transport, cfg.Project = environ, runner, core, "example.test/project"
	cfg.Stdout, cfg.Stderr = &stdout, &stderr
	if cfg.Mocks == nil {
		cfg.Mocks = []string{"sample-http"}
	}
	code := reporter.Run(context.Background(), cfg)
	return outcome{code, stdout.String(), stderr.String(), ""}
}

func scenarioRunner(core *fakeCore) *fakeRunner {
	r := sampleRunner()
	r.core = core
	return r
}

func modes(t *testing.T, f func(t *testing.T, leg bool)) {
	for name, leg := range map[string]bool{"standalone": false, "leg": true} {
		t.Run(name, func(t *testing.T) { f(t, leg) })
	}
}

func TestOnlyTheNamedTestSeesItsScenario(t *testing.T) {
	modes(t, func(t *testing.T, leg bool) {
		core := &fakeCore{versions: []string{"v1"}, leg: leg}
		runner := scenarioRunner(core)
		runner.items[0], runner.items[1] = runner.items[1], runner.items[0] // TestFails, TestPasses, TestSkipped
		out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, scenariosFor("sample-http", "TestPasses"))})
		want := map[string]string{"TestFails": "{}", "TestPasses": delayed, "TestSkipped": "{}"}
		for name, held := range want {
			if runner.held[name] != held {
				t.Errorf("%s ran while %s held, want %s\n%s", name, runner.held[name], held, out.stderr)
			}
		}
	})
}

// mockCalls is the calls that reached the Mock Studio core, as "METHOD path".
func mockCalls(core *fakeCore) []string {
	var out []string
	for _, c := range core.calls {
		if c.host == mocksHost {
			out = append(out, c.method+" "+c.path)
		}
	}
	return out
}

// resultOf is the result and the failure text the core holds for a test of sampleRunner's package.
func resultOf(core *fakeCore, name string) (string, string) {
	for _, res := range core.results {
		if res["step_id"] == "example.test/p."+name {
			result, _ := res["result"].(string)
			failure, _ := res["failure"].(string)
			return result, failure
		}
	}
	return "", ""
}

const (
	setCall   = "PUT /v1/runs/" + runID + "/mocks/sample-http/settings"
	resetCall = "POST /v1/runs/" + runID + "/reset"
)

// Each case changes one thing of a file that is accepted (the first subtest) and must be refused
// before the core hears anything.
func TestAScenariosFileThatCannotBeUsedIsRefusedBeforeAnyCall(t *testing.T) {
	good := scenariosFor("sample-http", "TestPasses")
	change := func(old, new string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("the accepted file holds no %s", old)
		}
		return strings.Replace(good, old, new, 1)
	}
	entry := good[strings.Index(good, "[")+1 : strings.LastIndex(good, "]")]
	cases := []struct {
		name, file string
		want       []string
		leg        bool // in a leg no other refusal can stand in for the one under test
	}{
		{"does not parse", change(`]}`, `]`), []string{"does not parse"}, false},
		{"an unknown field", change(`"mock":`, `"wait":true,"mock":`), []string{"unknown field", `"wait"`}, false},
		{"text after the end", good + " {}", []string{"text after the end"}, false},
		{"a stray bracket after the end", good + "]", []string{"text after the end"}, false},
		{"no test", change(`"test":"example.test/p.TestPasses",`, ""), []string{"entry 1", "has no test"}, false},
		{"no mock", change(`"mock":"sample-http",`, ""), []string{"entry 1 (example.test/p.TestPasses)", "scenario.mock"}, false},
		{"no setting", change(`{"delay_ms":5}`, `{}`), []string{"entry 1 (example.test/p.TestPasses)", "no setting"}, false},
		{"a mock name that changes the path", change(`"sample-http"`, `".."`), []string{"entry 1 (example.test/p.TestPasses)", `".."`}, false},
		{"a mock name that changes the path, in a leg", change(`"sample-http"`, `".."`), []string{"entry 1 (example.test/p.TestPasses)", `".."`}, true},
		{"a mock name with a slash", change(`"sample-http"`, `"a/b"`), []string{"entry 1", `"a/b"`}, false},
		{"a mock name with a slash, in a leg", change(`"sample-http"`, `"a/b"`), []string{"entry 1", `"a/b"`}, true},
		{"two entries for one test", change(entry, entry+","+entry), []string{"entry 2", "example.test/p.TestPasses", "again"}, false},
	}
	t.Run("the file the cases change is accepted", func(t *testing.T) {
		core := &fakeCore{versions: []string{"v1"}}
		out := runScenarios(t, core, scenarioRunner(core), reporter.Config{Scenarios: writeScenarios(t, good)})
		if got := mockCalls(core); !slices.Equal(got, []string{setCall, resetCall}) {
			t.Fatalf("mock calls %v\n%s", got, out.stderr)
		}
	})
	refused := func(t *testing.T, leg bool, cfg reporter.Config, want ...string) {
		t.Helper()
		core := &fakeCore{versions: []string{"v1"}, leg: leg}
		runner := scenarioRunner(core)
		out := runScenarios(t, core, runner, cfg)
		if out.code != reporter.ExitRefused || len(core.calls) != 0 || len(runner.handed) != 0 {
			t.Errorf("exit %d, calls %v, tests run %d; want exit 2 and nothing", out.code, core.paths(), len(runner.handed))
		}
		for _, w := range want {
			if !strings.Contains(out.stderr, w) {
				t.Errorf("the refusal %q does not say %q", out.stderr, w)
			}
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			refused(t, c.leg, reporter.Config{Scenarios: writeScenarios(t, c.file)}, c.want...)
		})
	}
	t.Run("a file that cannot be read", func(t *testing.T) {
		refused(t, false, reporter.Config{Scenarios: filepath.Join(t.TempDir(), "absent.json")}, "cannot be read", "absent.json")
	})
	t.Run("together with per-package", func(t *testing.T) {
		refused(t, false, reporter.Config{Scenarios: writeScenarios(t, good), PerPackage: true}, "-per-package")
	})
}

func TestAnEntryTheRunCannotHonourIsRefusedBeforeTheRunIsOpened(t *testing.T) {
	cases := []struct {
		name, file string
		want       []string
	}{
		{"a listed package without that test", scenariosFor("sample-http", "TestGone"), []string{"entry 1 (example.test/p.TestGone)", "names no test"}},
		{"a mock the standalone run would not hold", scenariosFor("other-mock", "TestPasses"), []string{"entry 1 (example.test/p.TestPasses)", "add -mock other-mock"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			core := &fakeCore{versions: []string{"v1"}}
			runner := scenarioRunner(core)
			out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, c.file)})
			if got := core.paths(); out.code != reporter.ExitRefused || !slices.Equal(got, []string{"GET /v1/spec"}) || len(runner.handed) != 0 {
				t.Errorf("exit %d, calls %v; want exit 2 and no open call", out.code, got)
			}
			for _, w := range c.want {
				if !strings.Contains(out.stderr, w) {
					t.Errorf("the refusal %q does not say %q", out.stderr, w)
				}
			}
		})
	}
	t.Run("inside a leg the mock need not be asked for", func(t *testing.T) {
		core := &fakeCore{versions: []string{"v1"}, leg: true}
		runner := scenarioRunner(core)
		out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, scenariosFor("other-mock", "TestPasses"))})
		if runner.held["TestPasses"] != `{"other-mock":{"delay_ms":5}}` {
			t.Errorf("TestPasses ran while %s held\n%s", runner.held["TestPasses"], out.stderr)
		}
	})
}

func TestAnEntryOfAPackageThatWasNotListedIsNotRefused(t *testing.T) {
	cases := []struct {
		name, test, want string
		broken           bool
	}{
		{"the package was not named", "other.test/q.TestElsewhere", "was not used: its package was not listed", false},
		{"listing the package failed", "example.test/broken.TestX", "was not used: listing its package failed", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			core := &fakeCore{versions: []string{"v1"}}
			runner := scenarioRunner(core)
			if c.broken {
				runner.items = append(runner.items, reporter.Item{Package: "example.test/broken", ListFailure: "does not build"})
				runner.outcomes[""] = reporter.Outcome{Result: reporter.ResultError, Failure: "does not build"}
			}
			file := `{"scenarios":[{"test":"` + c.test + `","scenario":{"mock":"not-asked","settings":{"delay_ms":5}}}]}`
			out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, file)})
			if out.code != reporter.ExitFail || len(core.results) != len(runner.items) || len(mockCalls(core)) != 0 {
				t.Errorf("exit %d, %d results, mock calls %v", out.code, len(core.results), mockCalls(core))
			}
			if n := strings.Count(out.stderr, c.want); n != 1 || !strings.Contains(out.stderr, c.test) {
				t.Errorf("want one line saying %q about %s: %q", c.want, c.test, out.stderr)
			}
		})
	}
}

func TestTheSettingsAreSentAsWrittenAndResetAfterAFailingTest(t *testing.T) {
	const settings = `{"a":9007199254740993,"b":"slow","c":{"d":[null,true]},"e":null}`
	modes(t, func(t *testing.T, leg bool) {
		core := &fakeCore{versions: []string{"v1"}, leg: leg}
		runner := scenarioRunner(core)
		file := `{"scenarios":[{"test":"example.test/p.TestFails","scenario":{"mock":"sample-http","settings":` + settings + `}}]}`
		out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, file)})
		if got := mockCalls(core); !slices.Equal(got, []string{setCall, resetCall}) {
			t.Fatalf("mock calls %v\n%s", got, out.stderr)
		}
		for _, c := range core.calls {
			if c.host == mocksHost && c.method == http.MethodPut && string(c.body) != settings {
				t.Errorf("the settings were sent as %s", c.body)
			}
		}
		if result, _ := resultOf(core, "TestFails"); result != reporter.ResultFail {
			t.Errorf("TestFails is %q", result)
		}
		if runner.held["TestSkipped"] != "{}" || core.held() != "{}" {
			t.Errorf("after the failing test %s held, and at the end %s", runner.held["TestSkipped"], core.held())
		}
	})
}

func TestATestWhoseScenarioWasNotSetIsNotRun(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeCore)
		why   string
		calls []string
	}{
		{"the core refuses", func(f *fakeCore) { f.refuseMock, f.refuseMessage = "sample-http", "no such setting" }, "[setting-refused]: no such setting", []string{setCall, resetCall}},
		{"the answer is lost", func(f *fakeCore) { f.loseSetAnswer = true }, "got no answer", []string{setCall, resetCall}},
		{"a redirect that would drop the settings, 301", func(f *fakeCore) { f.redirectSet = http.StatusMovedPermanently }, "status 301", []string{setCall, resetCall}},
		{"a redirect that would drop the settings, 302", func(f *fakeCore) { f.redirectSet = http.StatusFound }, "status 302", []string{setCall, resetCall}},
		{"a redirect that would drop the settings, 303", func(f *fakeCore) { f.redirectSet = http.StatusSeeOther }, "status 303", []string{setCall, resetCall}},
		{"no mocks_core_url", func(f *fakeCore) { f.noMocksCoreURL = true }, "names no mocks_core_url", nil},
		{"no run credential", func(f *fakeCore) { f.noRunCredential = true }, "no run credential", nil},
	}
	targets := []struct{ name, url string }{
		{"a subdomain", "http://sub." + mocksHost},
		{"an unrelated host", "http://elsewhere.example.net"},
		{"another port", "http://" + mocksHost + ":8443"},
		{"another scheme", "https://" + mocksHost},
	}
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, to := range targets {
			cases = append(cases, struct {
				name  string
				setup func(*fakeCore)
				why   string
				calls []string
			}{fmt.Sprintf("a redirect to %s, %d", to.name, status), func(f *fakeCore) { f.redirectSet, f.redirectTo = status, to.url },
				fmt.Sprintf("status %d", status), []string{setCall, resetCall}})
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			core := &fakeCore{versions: []string{"v1"}}
			c.setup(core)
			runner := scenarioRunner(core)
			out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, scenariosFor("sample-http", "TestPasses"))})
			if _, ran := runner.handed["TestPasses"]; ran {
				t.Error("the test ran although its scenario was not set")
			}
			result, failure := resultOf(core, "TestPasses")
			if result != reporter.ResultError || !strings.Contains(failure, "not run: the mock sample-http could not be set") || !strings.Contains(failure, c.why) {
				t.Errorf("TestPasses is %q with %q, want error saying %q", result, failure, c.why)
			}
			if got := core.elsewhere(); len(got) != 0 {
				t.Errorf("calls arrived at another address: %v", got)
			}
			if core.redirectSet != 0 {
				line := fmt.Sprintf("the core answered PUT http://%s/v1/runs/%s/mocks/sample-http/settings with status %d\n", mocksHost, runID, core.redirectSet)
				if !strings.Contains(out.stderr, line) || strings.Contains(out.stderr, standaloneRunCred) || (core.redirectTo != "" && strings.Contains(out.stderr, core.redirectTo)) {
					t.Errorf("stderr %q, want %q, no credential and not the new address", out.stderr, line)
				}
			}
			if got := mockCalls(core); !slices.Equal(got, c.calls) {
				t.Errorf("mock calls %v, want %v", got, c.calls)
			}
			if len(runner.handed) != 2 || runner.held["TestFails"] != "{}" {
				t.Errorf("the later tests: %d run, TestFails saw %s", len(runner.handed), runner.held["TestFails"])
			}
			if out.code != reporter.ExitFail || !strings.Contains(out.stdout, "verdict=error") {
				t.Errorf("exit %d, stdout %q", out.code, out.stdout)
			}
		})
	}
}

// The call here carries the test run's credential, which a client keeps for a subdomain.
func TestACallWithTheTestRunsCredentialIsNotRedirectedAway(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}, redirectResult: http.StatusTemporaryRedirect, redirectTo: "http://sub." + coreHost}
	out := run(t, core, passingRunner())
	if got := core.elsewhere(); len(got) != 0 {
		t.Errorf("calls arrived at another address: %v", got)
	}
	if out.code != reporter.ExitFail || !strings.Contains(out.stderr, "status 307") || strings.Contains(out.stderr, testToken) || strings.Contains(out.stderr, core.redirectTo) {
		t.Errorf("exit %d, stderr %q", out.code, out.stderr)
	}
}

func TestARedirectWithinTheSameAddressIsFollowed(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			core := &fakeCore{versions: []string{"v1"}, redirectSet: status, redirectTo: "http://" + mocksHost + movedPath}
			runner := scenarioRunner(core)
			out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, scenariosFor("sample-http", "TestPasses"))})
			moved := "PUT " + movedPath + "/v1/runs/" + runID + "/mocks/sample-http/settings"
			if got := mockCalls(core); !slices.Equal(got, []string{setCall, moved, resetCall}) {
				t.Fatalf("mock calls %v\n%s", got, out.stderr)
			}
			// The double refuses a call without the credential, so a held setting proves it was sent.
			if runner.held["TestPasses"] != delayed {
				t.Errorf("TestPasses ran while %s held, want %s", runner.held["TestPasses"], delayed)
			}
		})
	}
}

func TestAfterAFailedResetNoLaterTestIsRun(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}, refuseReset: true}
	runner := scenarioRunner(core)
	out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, scenariosFor("sample-http", "TestPasses", "TestSkipped"))})
	if got := mockCalls(core); !slices.Equal(got, []string{setCall, resetCall}) {
		t.Errorf("mock calls %v, want one set and one reset that is not sent again", got)
	}
	if result, _ := resultOf(core, "TestPasses"); result != reporter.ResultPass {
		t.Errorf("TestPasses ran under its scenario and is %q", result)
	}
	for _, name := range []string{"TestFails", "TestSkipped"} {
		result, failure := resultOf(core, name)
		if _, ran := runner.handed[name]; ran || result != reporter.ResultError || !strings.Contains(failure, "reset failed after example.test/p.TestPasses") {
			t.Errorf("%s: ran=%v result=%q failure=%q", name, ran, result, failure)
		}
	}
	if out.code != reporter.ExitFail || !strings.Contains(out.stderr, "reset-refused") {
		t.Errorf("exit %d, stderr %q", out.code, out.stderr)
	}
}

// A reset that fails after the last test leaves every result as it was, and still is not silent.
func TestAFailedResetAfterTheLastTestMakesTheExitNonZero(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}, refuseReset: true}
	runner := &fakeRunner{items: []reporter.Item{{Package: "example.test/p", Name: "TestPasses"}},
		outcomes: map[string]reporter.Outcome{"TestPasses": {Result: reporter.ResultPass}}}
	out := runScenarios(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, scenariosFor("sample-http", "TestPasses"))})
	if out.code != reporter.ExitFail || !strings.Contains(out.stdout, "verdict=pass") || !strings.Contains(out.stderr, "not reset after example.test/p.TestPasses") {
		t.Errorf("exit %d, stdout %q, stderr %q", out.code, out.stdout, out.stderr)
	}
}
