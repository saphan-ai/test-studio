package reporter_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"github.com/saphan-ai/test-studio/adapters/go-test/gotest"
	"github.com/saphan-ai/test-studio/adapters/go-test/reporter"
)

const (
	coreURL   = "http://core.example.test"
	testRunID = "tr-fixture"
	legRunID  = "leg-run-1"
	legToken  = "leg-run-credential-xyz"
	testToken = "ttr_fixture-credential-123"
)

// schemaSet compiles the specification's schemas with the validator the conformance suite uses.
type schemaSet struct{ event, result *jsonschema.Schema }

func loadSchemas(t *testing.T) schemaSet {
	t.Helper()
	compile := func(file string) *jsonschema.Schema {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "spec", "schemas", file))
		if err != nil {
			t.Fatal(err)
		}
		c := jsonschema.NewCompiler()
		c.Draft = jsonschema.Draft2020
		if err := c.AddResource(file, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		s, err := c.Compile(file)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return schemaSet{event: compile("tests-event-v1.schema.json"), result: compile("tests-run-result-v1.schema.json")}
}

func (s schemaSet) validate(schema *jsonschema.Schema, raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return err
	}
	return schema.Validate(doc)
}

type call struct {
	method, scheme, host, path string
	header                     http.Header
	body                       []byte
}

// fakeCore answers the calls of specification section 6 with the minimum a conversation needs and
// records every call. It is a double of the core, held to the same schemas by the tests.
type fakeCore struct {
	mu           sync.Mutex
	versions     []string
	leg          bool
	mocksCoreURL string // empty: the default http://mocks.example.test
	calls        []call
	closed       bool
	events       []json.RawMessage
	steps        map[string]string // step_id -> traceparent
	results      []map[string]any
	evidence     []evidence
	refuseStep   string

	// The Mock Studio core, which answers on mocksHost and holds settings between calls.
	settings        map[string]map[string]any // mock -> the settings that hold now
	refuseMock      string                    // setting this mock is refused, with refuseMessage
	refuseMessage   string
	loseSetAnswer   bool // the setting is applied and the answer is lost
	refuseReset     bool
	redirectSet     int    // a status that redirects the set call to redirectTo
	redirectResult  int    // a status that redirects a step result to redirectTo
	redirectTo      string // the redirect's target, before the call's path; empty: the address called
	noMocksCoreURL  bool
	noRunCredential bool
	endpoints       map[string]any // what the open and attach answers name; nil: no mock
}

const (
	mocksHost         = "mocks.example.test"
	coreHost          = "core.example.test"
	movedPath         = "/moved" // another path of the same address
	runID             = "conf-run-1"
	standaloneRunCred = "run_standalone-credential"
)

// held is the settings that hold now, as one line: "{}" when every mock is at its defaults.
func (f *fakeCore) held() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.settings) == 0 {
		return "{}"
	}
	raw, _ := json.Marshal(f.settings)
	return string(raw)
}

func (f *fakeCore) mocksCall(w http.ResponseWriter, r *http.Request, body []byte) {
	want := standaloneRunCred
	if f.leg {
		want = legToken
	}
	path, moved := strings.CutPrefix(r.URL.Path, movedPath)
	rest, ok := strings.CutPrefix(path, "/v1/runs/"+runID+"/")
	mock := strings.TrimSuffix(strings.TrimPrefix(rest, "mocks/"), "/settings")
	switch {
	case r.Header.Get("Authorization") != "Bearer "+want:
		f.refuse(w, 403, "run-credential-invalid")
	case ok && r.Method == http.MethodPost && rest == "reset":
		if f.refuseReset {
			f.refuse(w, 409, "reset-refused")
			return
		}
		f.settings = nil
		w.WriteHeader(204)
	case ok && r.Method == http.MethodGet && rest == "mocks/"+mock+"/settings":
		_ = json.NewEncoder(w).Encode(f.settings[mock])
	case ok && r.Method == http.MethodPut && rest == "mocks/"+mock+"/settings":
		if f.redirectSet != 0 && !moved {
			f.redirect(w, r, f.redirectSet)
			return
		}
		if mock == f.refuseMock {
			w.WriteHeader(422)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": f.refuseMessage, "reason_code": "setting-refused"})
			return
		}
		var doc map[string]any
		_ = json.Unmarshal(body, &doc)
		if f.settings == nil {
			f.settings = map[string]map[string]any{}
		}
		f.settings[mock] = doc
		_ = json.NewEncoder(w).Encode(map[string]any{"applied": doc})
	default:
		f.refuse(w, 404, "request-invalid")
	}
}

// redirect answers status with redirectTo, or the address that was called, before the call's path.
func (f *fakeCore) redirect(w http.ResponseWriter, r *http.Request, status int) {
	to := f.redirectTo
	if to == "" {
		to = "http://" + r.URL.Host
	}
	w.Header().Set("Location", to+r.URL.Path)
	w.WriteHeader(status)
}

// elsewhere is the calls that arrived at neither the core's address nor the Mock Studio core's.
func (f *fakeCore) elsewhere() []string {
	var out []string
	for _, c := range f.calls {
		if !knownAddress(c.scheme, c.host) {
			out = append(out, c.method+" "+c.scheme+"://"+c.host+c.path+" "+c.header.Get("Authorization"))
		}
	}
	return out
}

func knownAddress(scheme, host string) bool {
	return scheme == "http" && (host == coreHost || host == mocksHost)
}

type evidence struct{ digest, step, kind, body string }

func (f *fakeCore) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f.ServeHTTP(rec, req)
	if f.loseSetAnswer && req.URL.Host == mocksHost && req.Method == http.MethodPut {
		return nil, errors.New("connection reset by peer")
	}
	return rec.Result(), nil
}

func (f *fakeCore) refuse(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": "The fake core refused this. NEXT — fix it.", "reason_code": code})
}

func (f *fakeCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body []byte
	if r.Body != nil { // a client request without a body carries a nil Body until a real server hands it one
		body, _ = io.ReadAll(r.Body)
	}
	f.calls = append(f.calls, call{r.Method, r.URL.Scheme, r.URL.Host, r.URL.Path, r.Header.Clone(), body})
	if !knownAddress(r.URL.Scheme, r.URL.Host) {
		return // another address: it accepts whatever arrives, so a followed redirect reads as success
	}
	if r.URL.Host == mocksHost {
		f.mocksCall(w, r, body)
		return
	}
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	mocksURL := f.mocksCoreURL
	if mocksURL == "" {
		mocksURL = "http://" + mocksHost
	}
	if f.noMocksCoreURL {
		mocksURL = ""
	}
	opened := map[string]any{"test_run_id": testRunID, "run_id": "conf-run-1", "credential": testToken, "started_at": "2026-10-30T00:00:00.000Z", "mocks_core_url": mocksURL, "endpoints": map[string]any{}}
	if f.endpoints != nil {
		opened["endpoints"] = f.endpoints
	}
	switch {
	case r.URL.Path == "/v1/spec":
		reply(200, map[string]any{"versions": f.versions, "core": map[string]any{"name": "fake-core", "version": "0"}})
	case r.URL.Path == "/v1/test-runs" && r.Method == "POST":
		if f.leg {
			f.refuse(w, 403, "run-open-not-allowed")
			return
		}
		if !f.noRunCredential {
			opened["run_credential"] = standaloneRunCred
		}
		reply(201, opened)
	case r.URL.Path == "/v1/runs/"+legRunID+"/test-runs":
		if r.Header.Get("Authorization") != "Bearer "+legToken {
			f.refuse(w, 403, "run-credential-invalid")
			return
		}
		reply(201, opened)
	case strings.HasPrefix(r.URL.Path, "/v1/test-runs/"+testRunID+"/"):
		if f.closed || r.Header.Get("Authorization") != "Bearer "+testToken {
			f.refuse(w, 403, "run-credential-invalid")
			return
		}
		f.testRunCall(w, r, body, reply)
	default:
		f.refuse(w, 404, "request-invalid")
	}
}

func (f *fakeCore) testRunCall(w http.ResponseWriter, r *http.Request, body []byte, reply func(int, any)) {
	var doc map[string]any
	_ = json.Unmarshal(body, &doc)
	rest := strings.TrimPrefix(r.URL.Path, "/v1/test-runs/"+testRunID+"/")
	if digest, ok := strings.CutPrefix(rest, "evidence/"); ok {
		sum := sha256.Sum256(body)
		if r.Method != http.MethodPut || digest != hex.EncodeToString(sum[:]) {
			f.refuse(w, 422, "evidence-digest-mismatch")
			return
		}
		f.evidence = append(f.evidence, evidence{digest: digest, step: r.Header.Get("Tests-Step-Id"), kind: r.Header.Get("Tests-Evidence-Kind"), body: string(body)})
		reply(201, map[string]any{})
		return
	}
	switch rest {
	case "steps":
		if strings.Contains(string(body), f.refuseStep) && f.refuseStep != "" {
			f.refuse(w, 403, "step-start-refused")
			return
		}
		if f.steps == nil {
			f.steps = map[string]string{}
		}
		id, _ := doc["step_id"].(string)
		trace := fmt.Sprintf("%032x", len(f.steps)+1)
		tp := "00-" + trace + "-00f067aa0ba902b7-01"
		f.steps[id] = tp
		reply(201, map[string]any{"step_id": id, "correlation_id": trace, "traceparent": tp, "baggage": "mocks.run=conf-run-1,mocks.step=" + id})
	case "step-results":
		if f.redirectResult != 0 {
			f.redirect(w, r, f.redirectResult)
			return
		}
		f.results = append(f.results, doc)
		reply(200, map[string]any{})
	case "events":
		f.events = append(f.events, body)
		reply(202, map[string]any{})
	case "close":
		f.closed = true
		counts, _ := doc["counts"].(map[string]any)
		verdict, _ := doc["verdict"].(string)
		digest := "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		reply(200, map[string]any{
			"schema": "tests.run-result/v1", "run_id": "conf-run-1", "test_run_id": testRunID, "project": "example.test/project",
			"verdict": verdict, "counts": counts, "started_at": doc["started_at"], "ended_at": doc["ended_at"], "events_digest": digest,
			"adapter": doc["adapter"], "evidence_line": "- evidence: test-studio-run conf-run-1/" + testRunID + " verdict=" + verdict + " events=" + digest,
		})
	default:
		f.refuse(w, 404, "request-invalid")
	}
}

func (f *fakeCore) paths() []string {
	var out []string
	for _, c := range f.calls {
		out = append(out, c.method+" "+c.path)
	}
	return out
}

// fakeRunner stands for `go test`: its items and their outcomes are fixed.
type fakeRunner struct {
	items    []reporter.Item
	outcomes map[string]reporter.Outcome
	listErr  error
	handed   map[string][]string
	core     *fakeCore         // when set, held notes the settings that held while each test ran
	held     map[string]string // test name -> fakeCore.held while it ran
}

func (f *fakeRunner) List(context.Context) ([]reporter.Item, error) { return f.items, f.listErr }

func (f *fakeRunner) Run(_ context.Context, it reporter.Item, env []string) reporter.Outcome {
	if f.handed == nil {
		f.handed = map[string][]string{}
	}
	f.handed[it.Name] = env
	if f.core != nil {
		if f.held == nil {
			f.held = map[string]string{}
		}
		f.held[it.Name] = f.core.held()
	}
	return f.outcomes[it.Name]
}

func sampleRunner() *fakeRunner {
	return &fakeRunner{
		items: []reporter.Item{{Package: "example.test/p", Name: "TestPasses"}, {Package: "example.test/p", Name: "TestFails"}, {Package: "example.test/p", Name: "TestSkipped"}},
		outcomes: map[string]reporter.Outcome{
			"TestPasses":  {Result: "pass", Duration: 12 * time.Millisecond, Output: "=== RUN TestPasses\n--- PASS: TestPasses\n"},
			"TestFails":   {Result: "fail", Duration: 3 * time.Millisecond, Failure: "x_test.go:9: boom", Output: "x_test.go:9: boom\n"},
			"TestSkipped": {Result: "skip", Output: "skipped\n"},
		},
	}
}

type fakePackageRunner struct {
	*fakeRunner
	packages int
	env      []string // what the last RunPackage was handed
}

func (f *fakePackageRunner) RunPackage(_ context.Context, items []reporter.Item, env []string) map[string]reporter.Outcome {
	f.packages++
	f.env = env
	out := make(map[string]reporter.Outcome, len(items))
	for _, it := range items {
		out[it.Name] = f.outcomes[it.Name]
	}
	return out
}

func TestPackageModeReportsTheSameStepsAndResults(t *testing.T) {
	individualCore := &fakeCore{versions: []string{"v1"}}
	individual := sampleRunner()
	run(t, individualCore, individual)
	packageCore := &fakeCore{versions: []string{"v1"}}
	batch := &fakePackageRunner{fakeRunner: sampleRunner()}
	var stdout, stderr bytes.Buffer
	code := reporter.Run(context.Background(), reporter.Config{
		Environ: []string{"TESTS_CORE_URL=" + coreURL}, Runner: batch, PerPackage: true,
		Transport: packageCore, Project: "example.test/project", Stdout: &stdout, Stderr: &stderr,
	})
	if code != reporter.ExitFail {
		t.Fatalf("exit %d, want fail: %s", code, stderr.String())
	}
	if batch.packages != 1 {
		t.Errorf("package calls = %d, want 1", batch.packages)
	}
	if len(batch.handed) != 0 {
		t.Errorf("per-test runs occurred: %v", batch.handed)
	}
	if len(packageCore.steps) != len(individualCore.steps) {
		t.Fatalf("step counts differ: %d vs %d", len(packageCore.steps), len(individualCore.steps))
	}
	for id := range individualCore.steps {
		if _, ok := packageCore.steps[id]; !ok {
			t.Errorf("missing step %s", id)
		}
	}
	results := func(core *fakeCore) map[string]string {
		out := map[string]string{}
		for _, result := range core.results {
			out[result["step_id"].(string)] = result["result"].(string)
		}
		return out
	}
	if !reflect.DeepEqual(results(individualCore), results(packageCore)) {
		t.Errorf("results differ: %v vs %v", results(individualCore), results(packageCore))
	}
	if len(packageCore.evidence) != len(individualCore.evidence) {
		t.Errorf("evidence counts differ: %d vs %d", len(packageCore.evidence), len(individualCore.evidence))
	}
}

func TestPackageModeDoesNotRunARefusedStep(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "refused-ran")
	base := gotest.Runner{Packages: []string{"./testdata/steprefusal"}, Dir: "..", Environ: append(os.Environ(), "REFUSED_TEST_MARKER="+marker)}
	var expectedCounts map[string]any
	var expectedLine string
	for _, perPackage := range []bool{false, true} {
		core := &fakeCore{versions: []string{"v1"}, refuseStep: "TestRefused"}
		var stdout, stderr bytes.Buffer
		code := reporter.Run(context.Background(), reporter.Config{
			Environ: []string{"TESTS_CORE_URL=" + coreURL}, Runner: base, PerPackage: perPackage,
			Transport: core, Project: "example.test/project", Stdout: &stdout, Stderr: &stderr,
		})
		if code != reporter.ExitFail {
			t.Errorf("package=%v exit=%d, want %d: %s", perPackage, code, reporter.ExitFail, stderr.String())
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("package=%v: refused test ran", perPackage)
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if !strings.Contains(stderr.String(), "the step for") || !strings.Contains(stderr.String(), "TestRefused") || !strings.Contains(stderr.String(), "so the test was not run and is not in the result") {
			t.Errorf("package=%v: refused-step reason missing: %s", perPackage, stderr.String())
		}
		if len(core.steps) != 1 || len(core.results) != 1 || core.results[0]["result"] != reporter.ResultPass {
			t.Errorf("package=%v: steps=%v results=%v, want one accepted pass", perPackage, core.steps, core.results)
		}
		if !strings.Contains(stderr.String(), "1 calls were refused or failed") {
			t.Errorf("package=%v: refusal count missing: %s", perPackage, stderr.String())
		}
		var counts map[string]any
		for _, c := range core.calls {
			if strings.HasSuffix(c.path, "/close") {
				var doc struct {
					Counts map[string]any `json:"counts"`
				}
				if err := json.Unmarshal(c.body, &doc); err != nil {
					t.Fatal(err)
				}
				counts = doc.Counts
			}
		}
		if counts == nil {
			t.Fatal("no close counts")
		}
		if !perPackage {
			expectedCounts, expectedLine = counts, stdout.String()
		} else if !reflect.DeepEqual(counts, expectedCounts) || stdout.String() != expectedLine {
			t.Errorf("package run differs from individual: counts=%v vs %v, result line=%q vs %q", counts, expectedCounts, stdout.String(), expectedLine)
		}
	}
}

type outcome struct {
	code           int
	stdout, stderr string
	resultFile     string
}

func run(t *testing.T, core *fakeCore, runner reporter.Runner, environ ...string) outcome {
	t.Helper()
	return runWith(t, core, runner, reporter.Config{}, environ...)
}

// runWith is run with the fields of cfg that a test chooses.
func runWith(t *testing.T, core *fakeCore, runner reporter.Runner, cfg reporter.Config, environ ...string) outcome {
	t.Helper()
	resultFile := filepath.Join(t.TempDir(), "result.json")
	var stdout, stderr bytes.Buffer
	cfg.Environ = append([]string{"TESTS_CORE_URL=" + coreURL, "TESTS_RESULT_FILE=" + resultFile}, environ...)
	cfg.Runner, cfg.Transport, cfg.Project, cfg.Stdout, cfg.Stderr = runner, core, "example.test/project", &stdout, &stderr
	code := reporter.Run(context.Background(), cfg)
	return outcome{code, stdout.String(), stderr.String(), resultFile}
}

func TestStandaloneRunReportsEveryTest(t *testing.T) {
	schemas := loadSchemas(t)
	core := &fakeCore{versions: []string{"v1"}}
	runner := sampleRunner()
	out := run(t, core, runner)
	if out.code != reporter.ExitFail {
		t.Fatalf("exit %d, want %d (one test fails)\n%s", out.code, reporter.ExitFail, out.stderr)
	}
	want := []string{"GET /v1/spec", "POST /v1/test-runs"}
	if got := core.paths(); len(got) < 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("calls begin %v, want %v", got, want)
	}
	if h := core.calls[1].header.Get("Tests-Spec-Version"); h != "v1" {
		t.Errorf("the open call declared spec version %q", h)
	}
	if len(core.steps) != 3 || len(core.results) != 3 {
		t.Fatalf("%d steps and %d results, want 3 and 3", len(core.steps), len(core.results))
	}
	for _, res := range core.results {
		id, _ := res["step_id"].(string)
		if _, ok := core.steps[id]; !ok {
			t.Errorf("a result names step %q, which was never started", id)
		}
		if _, ok := res["duration_ms"]; !ok {
			t.Errorf("result %v has no duration_ms", res)
		}
	}
	kinds := map[string]bool{}
	for i, raw := range core.events {
		if err := schemas.validate(schemas.event, raw); err != nil {
			t.Errorf("event %d does not validate: %v\n%s", i, err, raw)
		}
		var ev struct{ Kind string }
		_ = json.Unmarshal(raw, &ev)
		kinds[ev.Kind] = true
	}
	for _, k := range []string{"run.opened", "step.started", "step.finished", "run.closed"} {
		if !kinds[k] {
			t.Errorf("no %s event was emitted", k)
		}
	}
	raw, err := os.ReadFile(out.resultFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := schemas.validate(schemas.result, raw); err != nil {
		t.Errorf("the published run result does not validate: %v", err)
	}
	var rr struct {
		Counts reporter.Counts `json:"counts"`
	}
	_ = json.Unmarshal(raw, &rr)
	if rr.Counts != (reporter.Counts{Total: 3, Passed: 1, Failed: 1, Skipped: 1}) {
		t.Errorf("counts %+v", rr.Counts)
	}
	if line := strings.TrimSpace(out.stdout); !strings.HasPrefix(line, "- evidence: test-studio-run conf-run-1/"+testRunID+" verdict=fail events=sha256:") || strings.Contains(strings.TrimSpace(out.stdout), "\n") {
		t.Errorf("standard output is %q, want exactly the evidence line", out.stdout)
	}
}

func TestEachTestIsHandedItsOwnStepsTraceContext(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}}
	runner := sampleRunner()
	run(t, core, runner)
	seen := map[string]bool{}
	for name, env := range runner.handed {
		if len(env) != 2 || !strings.HasPrefix(env[0], "TESTS_STEP_TRACEPARENT=00-") || !strings.HasPrefix(env[1], "TESTS_STEP_BAGGAGE=mocks.run=conf-run-1,mocks.step=example.test/p."+name) {
			t.Errorf("%s was handed %v", name, env)
		}
		seen[env[0]] = true
		if want := core.steps["example.test/p."+name]; env[0] != "TESTS_STEP_TRACEPARENT="+want {
			t.Errorf("%s was handed %q, the core gave step %q %q", name, env[0], name, want)
		}
	}
	if len(seen) != 3 {
		t.Errorf("%d distinct traceparents for 3 tests", len(seen))
	}
}

func TestEachTestsOutputIsAttachedAsLogEvidenceOfItsStep(t *testing.T) {
	schemas := loadSchemas(t)
	core := &fakeCore{versions: []string{"v1"}}
	runner := sampleRunner()
	runner.outcomes["TestFails"] = reporter.Outcome{Result: "fail", Failure: "boom", Output: "boom with " + testToken + "\n"}
	run(t, core, runner)
	if len(core.evidence) != 3 {
		t.Fatalf("%d evidence uploads, want 3", len(core.evidence))
	}
	for _, ev := range core.evidence {
		if _, ok := core.steps[ev.step]; !ok || ev.kind != "log" {
			t.Errorf("evidence %+v does not name a started step with kind log", ev)
		}
		if strings.Contains(ev.body, testToken) {
			t.Errorf("evidence of %s holds a credential: %q", ev.step, ev.body)
		}
	}
	stored := 0
	for _, raw := range core.events {
		if !strings.Contains(string(raw), `"evidence.stored"`) {
			continue
		}
		stored++
		if err := schemas.validate(schemas.event, raw); err != nil {
			t.Errorf("evidence.stored does not validate: %v\n%s", err, raw)
		}
		if !strings.Contains(string(raw), `"redacted":true`) {
			t.Errorf("evidence.stored carries its payload unredacted: %s", raw)
		}
	}
	if stored != 3 {
		t.Errorf("%d evidence.stored events, want 3", stored)
	}
}

func TestRunClosedIsEmittedBeforeTheCloseCall(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}}
	run(t, core, sampleRunner())
	paths := core.paths()
	closeAt, closedEventAt := -1, -1
	for i, c := range core.calls {
		if strings.HasSuffix(c.path, "/close") {
			closeAt = i
		}
		if strings.HasSuffix(c.path, "/events") && strings.Contains(string(c.body), `"run.closed"`) {
			closedEventAt = i
		}
	}
	if closeAt < 0 || closedEventAt < 0 || closedEventAt > closeAt {
		t.Errorf("run.closed at call %d, close at call %d: %v", closedEventAt, closeAt, paths)
	}
}

func TestLegAttachesWithTheLegsCredentialAndNeverOpens(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}, leg: true}
	out := run(t, core, sampleRunner(), "MOCKS_RUN_ID="+legRunID, "MOCKS_RUN_TOKEN="+legToken)
	if out.code != reporter.ExitFail {
		t.Fatalf("exit %d\n%s", out.code, out.stderr)
	}
	attached := 0
	for _, c := range core.calls {
		if c.method == "POST" && c.path == "/v1/test-runs" {
			t.Fatalf("a run was opened inside a leg: %v", core.paths())
		}
		if c.path == "/v1/runs/"+legRunID+"/test-runs" {
			attached++
			if c.header.Get("Authorization") != "Bearer "+legToken || c.header.Get("Tests-Spec-Version") != "v1" {
				t.Errorf("the attach carried %v", c.header)
			}
		}
	}
	if attached != 1 {
		t.Errorf("%d attach calls, want 1: %v", attached, core.paths())
	}
}

func TestACoreServingOnlyV2IsRefusedByNameBeforeAnythingElse(t *testing.T) {
	core := &fakeCore{versions: []string{"v2"}}
	runner := sampleRunner()
	out := run(t, core, runner)
	if out.code != reporter.ExitRefused {
		t.Errorf("exit %d, want %d", out.code, reporter.ExitRefused)
	}
	if got := core.paths(); len(got) != 1 || got[0] != "GET /v1/spec" {
		t.Errorf("calls %v, want only GET /v1/spec", got)
	}
	if !strings.Contains(out.stderr, "serves spec versions [v2]") || !strings.Contains(out.stderr, "speaks v1") {
		t.Errorf("the refusal does not name both sides: %q", out.stderr)
	}
	if len(runner.handed) != 0 {
		t.Error("a test was run although the version was refused")
	}
}

func TestNothingToReport(t *testing.T) {
	cases := []struct {
		name    string
		environ []string
		runner  *fakeRunner
		want    int
		calls   int
	}{
		{"no core url", []string{"TESTS_CORE_URL="}, sampleRunner(), reporter.ExitRefused, 0},
		{"no test items", nil, &fakeRunner{}, reporter.ExitRefused, 1},
		{"listing failed", nil, &fakeRunner{listErr: errors.New("boom")}, reporter.ExitRefused, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			core := &fakeCore{versions: []string{"v1"}}
			out := run(t, core, c.runner, c.environ...)
			if out.code != c.want || len(core.calls) != c.calls {
				t.Errorf("exit %d after %d calls %v, want %d after %d\n%s", out.code, len(core.calls), core.paths(), c.want, c.calls, out.stderr)
			}
		})
	}
}

func TestCredentialsNeverReachAnyOutput(t *testing.T) {
	modes(t, func(t *testing.T, leg bool) {
		runCredential, environ := standaloneRunCred, []string{"MOCKS_RUN_TOKEN=" + legToken, "TESTS_RUN_TOKEN=child-token-value"}
		if leg {
			runCredential = legToken
			environ = append(environ, "MOCKS_RUN_ID="+legRunID)
		}
		// The Mock Studio core refuses one scenario with a message that repeats the run credential,
		// and accepts another, so both a refusal and a test under a scenario are looked at.
		core := &fakeCore{versions: []string{"v1"}, leg: leg, refuseMock: "refused-mock", refuseMessage: "refused for " + runCredential}
		runner := sampleRunner()
		// A test that prints a credential it was never given still cannot get one into the failure text
		// if it guessed one the adapter holds: the text is redacted before it is sent.
		runner.outcomes["TestFails"] = reporter.Outcome{Result: "fail", Failure: "token was " + testToken + " and " + legToken + " and " + "child-token-value"}
		file := strings.Replace(scenariosFor("sample-http", "TestSkipped"), "]}",
			`,{"test":"example.test/p.TestPasses","scenario":{"mock":"refused-mock","settings":{"delay_ms":5}}}]}`, 1)
		out := runWith(t, core, runner, reporter.Config{Scenarios: writeScenarios(t, file), Mocks: []string{"sample-http", "refused-mock"}}, environ...)
		secrets := []string{testToken, legToken, "child-token-value", standaloneRunCred}
		seen := map[string]string{"stdout": out.stdout, "stderr": out.stderr}
		for i, c := range core.calls {
			seen[fmt.Sprintf("body of call %d %s", i, c.path)] = string(c.body)
		}
		if raw, err := os.ReadFile(out.resultFile); err == nil {
			seen["result file"] = string(raw)
		} else {
			t.Errorf("no result file: %v\n%s", err, out.stderr)
		}
		for where, text := range seen {
			for _, s := range secrets {
				if strings.Contains(text, s) {
					t.Errorf("%s contains a credential: %q", where, text)
				}
			}
		}
		for _, name := range []string{"TestFails", "TestPasses"} {
			if _, failure := resultOf(core, name); !strings.Contains(failure, "[redacted]") {
				t.Errorf("failure text of %s %q was not redacted", name, failure)
			}
		}
		// What reporter.Run hands each test is only the step's trace context. That the runner's own
		// environment carries no credential is tested where the runner is built (cmd/tests-go-test).
		if len(runner.handed) != 2 {
			t.Errorf("%d tests ran, want TestFails and TestSkipped", len(runner.handed))
		}
		for name, env := range runner.handed {
			if len(env) != 2 || !strings.HasPrefix(env[0], "TESTS_STEP_TRACEPARENT=") || !strings.HasPrefix(env[1], "TESTS_STEP_BAGGAGE=") {
				t.Errorf("%s was handed %v, want only the step's traceparent and baggage", name, env)
			}
		}
	})
}

// A credential that straddles the size cut must not leave a prefix behind: the text is redacted
// first and cut afterwards. The token starts a few bytes before the cut, so a cut-then-redact
// order would keep its first bytes and no longer match the whole.
func TestACredentialAcrossTheTruncationCutIsRedacted(t *testing.T) {
	const failureCut, evidenceCut = 8<<10 - len("\n…[truncated]"), 1<<20 - len("\n…[truncated]")
	straddle := func(cut int) string {
		return strings.Repeat("x", cut-8) + testToken + strings.Repeat("y", 64)
	}
	core := &fakeCore{versions: []string{"v1"}}
	runner := sampleRunner()
	runner.outcomes["TestFails"] = reporter.Outcome{Result: "fail", Failure: straddle(failureCut), Output: straddle(evidenceCut)}
	run(t, core, runner)
	prefix := testToken[:6]
	var failure string
	for _, res := range core.results {
		if f, _ := res["failure"].(string); strings.Contains(f, "xxxx") {
			failure = f
		}
	}
	if failure == "" || strings.Contains(failure, prefix) {
		t.Errorf("failure text (%d bytes) is missing or keeps the credential's prefix %q", len(failure), prefix)
	}
	var log string
	for _, e := range core.evidence {
		if strings.Contains(e.body, "xxxx") {
			log = e.body
		}
	}
	if log == "" || strings.Contains(log, prefix) {
		t.Errorf("log evidence (%d bytes) is missing or keeps the credential's prefix %q", len(log), prefix)
	}
}

func TestScrubDropsCredentialsAndStaleStepContext(t *testing.T) {
	got := reporter.Scrub([]string{"PATH=/bin", "MOCKS_RUN_TOKEN=a", "TESTS_RUN_TOKEN=b", "TESTS_STEP_TRACEPARENT=c", "TESTS_STEP_BAGGAGE=d", "MOCKS_RUN_ID=r", "TESTS_MOCK_ENDPOINTS={}"})
	if strings.Join(got, ",") != "PATH=/bin,MOCKS_RUN_ID=r" {
		t.Errorf("got %v", got)
	}
}

func TestStepIDsAreUniqueAndBounded(t *testing.T) {
	long := strings.Repeat("a", 300)
	core := &fakeCore{versions: []string{"v1"}}
	runner := &fakeRunner{
		items:    []reporter.Item{{Package: long, Name: "TestX"}, {Package: long, Name: "TestX"}, {Package: "p", Name: "TestX"}},
		outcomes: map[string]reporter.Outcome{"TestX": {Result: "pass"}},
	}
	run(t, core, runner)
	if len(core.steps) != 3 {
		t.Fatalf("%d distinct step ids for 3 items", len(core.steps))
	}
	for id := range core.steps {
		if n := len([]rune(id)); n < 1 || n > 128 {
			t.Errorf("step id of %d characters", n)
		}
	}
}

func TestAnErrorResultMakesTheVerdictError(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}}
	runner := sampleRunner()
	runner.outcomes["TestSkipped"] = reporter.Outcome{Result: "error", Failure: "panic: boom"}
	out := run(t, core, runner)
	if out.code != reporter.ExitFail || !strings.Contains(out.stdout, "verdict=error") {
		t.Errorf("exit %d, stdout %q", out.code, out.stdout)
	}
}

func TestAPassingRunExitsZero(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}}
	runner := &fakeRunner{items: []reporter.Item{{Package: "p", Name: "TestA"}, {Package: "p", Name: "TestB"}},
		outcomes: map[string]reporter.Outcome{"TestA": {Result: "pass"}, "TestB": {Result: "skip"}}}
	out := run(t, core, runner)
	if out.code != reporter.ExitPass || !strings.Contains(out.stdout, "verdict=pass") {
		t.Errorf("exit %d, stdout %q, stderr %q", out.code, out.stdout, out.stderr)
	}
}

func passingRunner() *fakeRunner {
	return &fakeRunner{
		items:    []reporter.Item{{Package: "p", Name: "TestA"}},
		outcomes: map[string]reporter.Outcome{"TestA": {Result: "pass"}},
	}
}

func projectOfOpenOrAttach(t *testing.T, core *fakeCore) string {
	t.Helper()
	for _, c := range core.calls {
		if c.method != "POST" {
			continue
		}
		if c.path != "/v1/test-runs" && c.path != "/v1/runs/"+legRunID+"/test-runs" {
			continue
		}
		var req struct {
			Project string `json:"project"`
		}
		if err := json.Unmarshal(c.body, &req); err != nil {
			t.Fatalf("open or attach body: %v", err)
		}
		return req.Project
	}
	t.Fatal("no open or attach call")
	return ""
}

func runWithProject(t *testing.T, core *fakeCore, project string, environ ...string) outcome {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := reporter.Run(context.Background(), reporter.Config{
		Environ: append([]string{"TESTS_CORE_URL=" + coreURL}, environ...),
		Runner:  passingRunner(), Transport: core, Project: project, Stdout: &stdout, Stderr: &stderr,
	})
	return outcome{code, stdout.String(), stderr.String(), ""}
}

func TestTestsProjectIsTheProjectOfTheOpenAndOfTheAttach(t *testing.T) {
	long := strings.Repeat("p", 200)
	cases := []struct {
		name    string
		leg     bool
		project string
		environ []string
		want    string
	}{
		{"open sends TESTS_PROJECT over the given project", false, "from-flag", []string{"TESTS_PROJECT=p1"}, "p1"},
		{"attach sends TESTS_PROJECT over the given project", true, "from-flag", []string{"MOCKS_RUN_ID=" + legRunID, "MOCKS_RUN_TOKEN=" + legToken, "TESTS_PROJECT=p1"}, "p1"},
		{"empty TESTS_PROJECT leaves the given project on open", false, "from-flag", []string{"TESTS_PROJECT="}, "from-flag"},
		{"unset TESTS_PROJECT leaves the given project on open", false, "from-flag", nil, "from-flag"},
		{"empty TESTS_PROJECT leaves the given project on attach", true, "from-flag", []string{"MOCKS_RUN_ID=" + legRunID, "MOCKS_RUN_TOKEN=" + legToken, "TESTS_PROJECT="}, "from-flag"},
		{"unset TESTS_PROJECT leaves the given project on attach", true, "from-flag", []string{"MOCKS_RUN_ID=" + legRunID, "MOCKS_RUN_TOKEN=" + legToken}, "from-flag"},
		{"a 200-character TESTS_PROJECT is sent unchanged on open", false, "from-flag", []string{"TESTS_PROJECT=" + long}, long},
		{"a 200-character TESTS_PROJECT is sent unchanged on attach", true, "from-flag", []string{"MOCKS_RUN_ID=" + legRunID, "MOCKS_RUN_TOKEN=" + legToken, "TESTS_PROJECT=" + long}, long},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			core := &fakeCore{versions: []string{"v1"}, leg: c.leg}
			out := runWithProject(t, core, c.project, c.environ...)
			if out.code != reporter.ExitPass {
				t.Fatalf("exit %d, want %d: %s", out.code, reporter.ExitPass, out.stderr)
			}
			if got := projectOfOpenOrAttach(t, core); got != c.want {
				t.Errorf("project %q, want %q", got, c.want)
			}
		})
	}
}

func TestMocksCoreMismatchRefusesInsideALeg(t *testing.T) {
	const envURL = "http://other-mocks.example.test"
	const answerURL = "http://mocks.example.test"
	legEnv := []string{"MOCKS_RUN_ID=" + legRunID, "MOCKS_RUN_TOKEN=" + legToken}

	t.Run("differing addresses refuse and stop after the attach", func(t *testing.T) {
		core := &fakeCore{versions: []string{"v1"}, leg: true}
		out := runWithProject(t, core, "example.test/project", append(legEnv, "MOCKS_CORE_URL="+envURL)...)
		if out.code != reporter.ExitRefused {
			t.Errorf("exit %d, want %d: %s", out.code, reporter.ExitRefused, out.stderr)
		}
		if !strings.Contains(out.stderr, "mocks-core-mismatch") || !strings.Contains(out.stderr, envURL) || !strings.Contains(out.stderr, answerURL) {
			t.Errorf("stderr %q, want mocks-core-mismatch and both values", out.stderr)
		}
		if got := core.paths(); len(got) != 2 || got[0] != "GET /v1/spec" || got[1] != "POST /v1/runs/"+legRunID+"/test-runs" {
			t.Errorf("calls %v, want spec then attach and nothing after", got)
		}
		if len(core.events) != 0 || len(core.steps) != 0 || core.closed {
			t.Errorf("after the attach: events=%d steps=%d closed=%v, want none", len(core.events), len(core.steps), core.closed)
		}
	})

	continues := []struct {
		name         string
		leg          bool
		mocksCoreURL string
		environ      []string
	}{
		{"trailing slash on the environment address", true, answerURL, append(append([]string{}, legEnv...), "MOCKS_CORE_URL="+answerURL+"/")},
		{"trailing slash on the answer address", true, answerURL + "/", append(append([]string{}, legEnv...), "MOCKS_CORE_URL="+answerURL)},
		{"MOCKS_CORE_URL unset inside a leg", true, answerURL, append([]string{}, legEnv...)},
		{"MOCKS_CORE_URL empty inside a leg", true, answerURL, append(append([]string{}, legEnv...), "MOCKS_CORE_URL=")},
		{"outside a leg the variable is not compared", false, answerURL, []string{"MOCKS_CORE_URL=" + envURL}},
	}
	for _, c := range continues {
		t.Run(c.name, func(t *testing.T) {
			core := &fakeCore{versions: []string{"v1"}, leg: c.leg, mocksCoreURL: c.mocksCoreURL}
			out := runWithProject(t, core, "example.test/project", c.environ...)
			if out.code != reporter.ExitPass {
				t.Fatalf("exit %d, want %d: %s", out.code, reporter.ExitPass, out.stderr)
			}
			if len(core.steps) == 0 || !core.closed {
				t.Errorf("the run did not go on: steps=%d closed=%v calls=%v", len(core.steps), core.closed, core.paths())
			}
		})
	}
}

func TestAMockWithNoUsableAddressFailsTheOpening(t *testing.T) {
	const token, address = "ttr_shaped-extra-value-456", "http://mock.example.test/a"
	good := map[string]any{"protocol": "http", "url": address}
	for _, tc := range []struct {
		name      string
		endpoints map[string]any
		named     string // the mock the line names
	}{
		{"null", map[string]any{"a": nil}, "a"},
		{"no url", map[string]any{"a": map[string]any{"protocol": "http"}}, "a"},
		{"empty url", map[string]any{"a": map[string]any{"protocol": "http", "url": ""}}, "a"},
		{"no protocol", map[string]any{"a": map[string]any{"url": address}}, "a"},
		{"url a number", map[string]any{"a": map[string]any{"protocol": "http", "url": 7}}, "a"},
		{"a string", map[string]any{"a": address}, "a"},
		{"a list", map[string]any{"a": []any{good}}, "a"},
		{"one good beside one bad", map[string]any{"a": good, "b": map[string]any{"protocol": "grpc"}}, "b"},
		{"a name with line breaks", map[string]any{"bad\nmock\u2028name": nil}, "bad\nmock\u2028name"},
		{"holds a token", map[string]any{"a": map[string]any{"protocol": "http", "token": token}}, "a"},
	} {
		for _, perPackage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, per package %v", tc.name, perPackage), func(t *testing.T) {
				core := &fakeCore{versions: []string{"v1"}, endpoints: tc.endpoints}
				batch := &fakePackageRunner{fakeRunner: sampleRunner()}
				out := runWith(t, core, batch, reporter.Config{PerPackage: perPackage, Mocks: []string{"a"}})
				if out.code == reporter.ExitPass {
					t.Errorf("exit %d, want a failure", out.code)
				}
				if batch.env != nil || len(batch.handed) != 0 {
					t.Errorf("a test was started: %v %v", batch.env, batch.handed)
				}
				line := strings.TrimSuffix(out.stderr, "\n")
				want := "no usable address for the mock " + strconv.Quote(tc.named)
				if strings.ContainsAny(line, "\n\u2028") || !strings.Contains(line, want) || !strings.Contains(line, "NEXT — ") {
					t.Errorf("want one line with %q and a NEXT, got %q", want, out.stderr)
				}
				if said := out.stdout + out.stderr; strings.Contains(said, token) || strings.Contains(said, address) {
					t.Errorf("a value of the entry was printed: %q", said)
				}
				if got := core.paths(); !slices.Equal(got, []string{"GET /v1/spec", "POST /v1/test-runs"}) {
					t.Errorf("calls %v, want the version and the open only", got)
				}
			})
		}
	}
}

func TestALegDoesNotLookAtTheMockEntries(t *testing.T) {
	core := &fakeCore{versions: []string{"v1"}, leg: true, endpoints: map[string]any{"a": nil, "b": map[string]any{"url": 7}}}
	batch := &fakePackageRunner{fakeRunner: sampleRunner()}
	out := runWith(t, core, batch, reporter.Config{PerPackage: true, Mocks: []string{"a"}}, "MOCKS_RUN_ID="+legRunID, "MOCKS_RUN_TOKEN="+legToken)
	if len(core.results) != 3 || len(handedMockEndpoints(batch.env)) != 0 {
		t.Fatalf("%d results, handed %v: %s", len(core.results), handedMockEndpoints(batch.env), out.stderr)
	}
}

// handedMockEndpoints is the TESTS_MOCK_ENDPOINTS entries of env.
func handedMockEndpoints(env []string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "TESTS_MOCK_ENDPOINTS="); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestTestsAreHandedTheMocksOfAStandaloneRunOnly(t *testing.T) {
	endpoint := func(url string) map[string]any { return map[string]any{"protocol": "http", "url": url} }
	extra := endpoint("http://mock.example.test/a")
	extra["token"] = "ttr_shaped-extra-value-456"
	for _, tc := range []struct {
		name      string
		leg       bool
		endpoints map[string]any
		want      string // empty: the variable is absent
	}{
		{"one mock", false, map[string]any{"a": endpoint("http://mock.example.test/a")},
			`{"a":{"protocol":"http","url":"http://mock.example.test/a"}}`},
		{"two mocks", false, map[string]any{"a": endpoint("http://mock.example.test/a"), "b": endpoint("http://mock.example.test/b")},
			`{"a":{"protocol":"http","url":"http://mock.example.test/a"},"b":{"protocol":"http","url":"http://mock.example.test/b"}}`},
		{"an unknown field beside protocol and url", false, map[string]any{"a": extra},
			`{"a":{"protocol":"http","url":"http://mock.example.test/a"}}`},
		{"no mock", false, map[string]any{}, ""},
		{"inside a leg", true, map[string]any{"a": endpoint("http://mock.example.test/a")}, ""},
	} {
		for _, perPackage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, per package %v", tc.name, perPackage), func(t *testing.T) {
				core := &fakeCore{versions: []string{"v1"}, leg: tc.leg, endpoints: tc.endpoints}
				batch := &fakePackageRunner{fakeRunner: sampleRunner()}
				var environ []string
				if tc.leg {
					environ = []string{"MOCKS_RUN_ID=" + legRunID, "MOCKS_RUN_TOKEN=" + legToken}
				}
				out := runWith(t, core, batch, reporter.Config{PerPackage: perPackage}, environ...)
				envs := [][]string{batch.env}
				if !perPackage {
					envs = [][]string{batch.handed["TestPasses"], batch.handed["TestFails"], batch.handed["TestSkipped"]}
				}
				if len(core.results) != 3 {
					t.Fatalf("%d results, want 3: %s", len(core.results), out.stderr)
				}
				for _, env := range envs {
					got := handedMockEndpoints(env)
					switch {
					case tc.want == "" && len(got) != 0:
						t.Errorf("the test was handed %v, want the variable absent", got)
					case tc.want != "" && (len(got) != 1 || got[0] != tc.want):
						t.Errorf("the test was handed %v, want %s", got, tc.want)
					}
				}
			})
		}
	}
}
