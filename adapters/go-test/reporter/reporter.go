// Package reporter is the protocol half of the Go test adapter: it speaks the Test Studio test
// runner specification v1 (spec/TEST_RUNNER_V1.md) and knows nothing about how a Go test is
// started. A Runner supplies the test items and runs them; package gotest is the Runner that uses
// the `go` command.
package reporter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/saphan-ai/test-studio/adapters/go-test/tracectx"
)

// Adapter identity, written into every event and into the run result.
const (
	Name        = "tests-go-test"
	Version     = "0.1.0"
	SpecVersion = "v1"
)

// Exit statuses of Run.
const (
	ExitPass    = 0 // every test passed or was skipped, and every call to the core was accepted
	ExitFail    = 1 // the verdict is fail or error, or a call to the core was refused
	ExitRefused = 2 // the adapter did not start: bad environment, no test items, a spec version the core does not serve, or mocks-core-mismatch inside a leg
	ExitCore    = 3 // the core could not be reached, or it refused to open or close the test run
)

const (
	httpTimeout      = 30 * time.Second
	maxResponseBytes = 8 << 20
	maxSummaryRunes  = 512
	maxFailureBytes  = 8 << 10
	maxEvidenceBytes = 1 << 20
	maxStepIDRunes   = 128
	maxRedirects     = 10
	timeLayout       = "2006-01-02T15:04:05.000Z"
	redacted         = "[redacted]"
	minSecretLen     = 4
)

// Environment variables of specification section 4.
const (
	envCoreURL      = "TESTS_CORE_URL"
	envResultFile   = "TESTS_RESULT_FILE"
	envLegRunID     = "MOCKS_RUN_ID"
	envLegToken     = "MOCKS_RUN_TOKEN"
	envMocksCoreURL = "MOCKS_CORE_URL"
	envProject      = "TESTS_PROJECT"
	envRunToken     = "TESTS_RUN_TOKEN"
	// envMockEndpoints is the one variable the adapter writes: the tests of a standalone run read it.
	envMockEndpoints = "TESTS_MOCK_ENDPOINTS"
)

// Test results, as the specification names them.
const (
	ResultPass  = "pass"
	ResultFail  = "fail"
	ResultError = "error"
	ResultSkip  = "skip"
)

// Item is one test item. Package and Name together identify it; ListFailure is set instead of a
// test name when listing the package failed, and then the item stands for the package itself.
type Item struct {
	Package     string
	Name        string
	ListFailure string
}

// Outcome is what running one item produced.
type Outcome struct {
	Result   string // one of the Result constants
	Duration time.Duration
	Failure  string // text for fail and error; empty otherwise
	Output   string // everything the test printed, attached to its step as log evidence
}

// Runner lists test items and runs them one at a time.
type Runner interface {
	// List returns every test item of the project, in a stable order.
	List(ctx context.Context) ([]Item, error)
	// Run starts one item with env (KEY=value entries) added to its environment and waits for it.
	Run(ctx context.Context, it Item, env []string) Outcome
}

// PackageRunner optionally runs all listed items of one package in one process, with env (KEY=value
// entries) added to its environment. Its outcomes are keyed by test name. The reporter still owns every step, result, event and evidence upload.
type PackageRunner interface {
	RunPackage(ctx context.Context, items []Item, env []string) map[string]Outcome
}

// Config is one run of the adapter.
type Config struct {
	Environ    []string // KEY=value entries of the adapter's own environment
	Runner     Runner
	PerPackage bool              // run one go test process per package when Runner supports PackageRunner
	Transport  http.RoundTripper // nil for the default transport
	Project    string
	Mocks      []string // mocks to ask for when opening a standalone test run
	Scenarios  string   // path of the scenarios file; empty: no mock is controlled
	Stdout     io.Writer
	Stderr     io.Writer
}

// Scrub returns environ without the credentials of section 4, so a test never inherits them, and
// without an inherited TESTS_MOCK_ENDPOINTS, which holds another run's addresses: only this run's
// open answer says where its mocks listen.
func Scrub(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case envLegToken, envRunToken, tracectx.EnvTraceparent, tracectx.EnvBaggage, envMockEndpoints:
			continue
		}
		out = append(out, kv)
	}
	return out
}

type reporter struct {
	cfg     Config
	env     map[string]string
	client  *http.Client
	coreURL string
	secrets []string

	opened   openedRun
	mockEnv  []string // TESTS_MOCK_ENDPOINTS for every test process; empty: the variable is absent
	events   int
	refusals int // calls the core refused; reported, and they make the exit status non-zero

	scenarios        map[string]scenario // test (Item.display) -> the mock settings it runs under
	resetFailedAfter string              // the test after which the mocks were not reset; empty while they are known
}

// Run executes the whole conversation of specification section 1 and returns the exit status.
func Run(ctx context.Context, cfg Config) int {
	r := &reporter{cfg: cfg, env: map[string]string{}, client: &http.Client{Transport: cfg.Transport, Timeout: httpTimeout, CheckRedirect: followSameCall}}
	for _, kv := range cfg.Environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			r.env[k] = v
		}
	}
	for _, name := range []string{envLegToken, envRunToken} {
		r.addSecret(r.env[name])
	}
	if project := r.env[envProject]; project != "" {
		r.cfg.Project = project
	}
	r.coreURL = strings.TrimRight(r.env[envCoreURL], "/")
	if r.coreURL == "" {
		r.logf("%s is not set, so there is no Test Studio core to report to. NEXT — set it to the core's base URL.", envCoreURL)
		return ExitRefused
	}
	var entries []scenarioEntry
	if cfg.Scenarios != "" {
		if cfg.PerPackage {
			r.logf("refused: -scenarios cannot be used with -per-package, which runs a package's tests in one process, so no mock can be set between two of them. NEXT — remove -per-package.")
			return ExitRefused
		}
		var err error
		if entries, err = readScenarios(cfg.Scenarios); err != nil {
			r.logf("refused: %v. NEXT — correct the file named by -scenarios.", err)
			return ExitRefused
		}
	}
	if code := r.negotiate(ctx); code != ExitPass {
		return code
	}
	items, err := cfg.Runner.List(ctx)
	if err != nil {
		r.logf("the test items could not be listed: %v. NEXT — run `go test -list .` on the same packages and fix what it prints.", err)
		return ExitRefused
	}
	if len(items) == 0 {
		r.logf("no test item was found in the given packages, so no test run was opened. NEXT — name a package that holds tests.")
		return ExitRefused
	}
	if code := r.matchScenarios(entries, items); code != ExitPass {
		return code
	}
	started := time.Now().UTC()
	if code := r.open(ctx); code != ExitPass {
		return code
	}
	if err := r.handOnMockEndpoints(); err != nil {
		r.logf("%v.", err)
		return ExitCore
	}
	r.emit(ctx, "run.opened", "", "", "test run opened for project "+r.cfg.Project, "", nil)
	var counts Counts
	seen := map[string]bool{}
	if cfg.PerPackage {
		if _, ok := cfg.Runner.(PackageRunner); !ok {
			r.logf("package mode was requested, but this runner cannot run a package; running tests individually")
		}
	}
	if batch, ok := cfg.Runner.(PackageRunner); ok && cfg.PerPackage {
		for i := 0; i < len(items); {
			j := i + 1
			for j < len(items) && items[j].Package == items[i].Package {
				j++
			}
			r.runPackage(ctx, batch, items[i:j], seen, &counts)
			i = j
		}
	} else {
		for _, it := range items {
			r.runItem(ctx, it, stepID(it, seen), &counts)
		}
	}
	return r.finish(ctx, counts, started)
}

// negotiate asks which spec versions the core serves, before any other call, and refuses by name
// when it serves none this adapter speaks.
func (r *reporter) negotiate(ctx context.Context) int {
	var doc specDocument
	status, err := r.call(ctx, http.MethodGet, r.coreURL+"/v1/spec", "", nil, nil, &doc)
	if err != nil || status != http.StatusOK {
		r.logf("the core's GET /v1/spec could not be read (status %d, error %v), so no version was agreed. NEXT — check %s.", status, err, envCoreURL)
		return ExitCore
	}
	for _, v := range doc.Versions {
		if v == SpecVersion {
			return ExitPass
		}
	}
	r.logf("refused: the core serves spec versions [%s] and this adapter speaks %s. NEXT — use an adapter that speaks one of them, or a core that serves %s.", strings.Join(doc.Versions, ", "), SpecVersion, SpecVersion)
	return ExitRefused
}

// open attaches to the leg's run when the environment names one, and opens a standalone test run
// otherwise. It never opens a run inside a leg.
func (r *reporter) open(ctx context.Context) int {
	hdr := map[string]string{headerSpecVersion: SpecVersion}
	var status int
	var err error
	if legRun := r.env[envLegRunID]; legRun != "" {
		status, err = r.call(ctx, http.MethodPost, r.coreURL+"/v1/runs/"+url.PathEscape(legRun)+"/test-runs", r.env[envLegToken], hdr,
			openRequest{Project: r.cfg.Project}, &r.opened)
	} else {
		status, err = r.call(ctx, http.MethodPost, r.coreURL+"/v1/test-runs", "", hdr,
			openRequest{Project: r.cfg.Project, Mocks: r.cfg.Mocks}, &r.opened)
	}
	if err != nil || status != http.StatusCreated || r.opened.TestRunID == "" || r.opened.Credential == "" {
		r.logf("the core did not open or attach the test run (status %d, error %v). NEXT — read the refusal above, or check %s and %s.", status, err, envCoreURL, envLegRunID)
		return ExitCore
	}
	r.addSecret(r.opened.Credential)
	r.addSecret(r.opened.RunCredential)
	if r.env[envLegRunID] != "" {
		mocksEnv := strings.TrimRight(r.env[envMocksCoreURL], "/")
		mocksAnswer := strings.TrimRight(r.opened.MocksCoreURL, "/")
		if mocksEnv != "" && mocksAnswer != "" && mocksEnv != mocksAnswer {
			r.logf("refused [mocks-core-mismatch]: %s is %s and the core's answer names %s, which must be one service. NEXT — start the leg again with matching endpoints.", envMocksCoreURL, mocksEnv, mocksAnswer)
			return ExitRefused
		}
	}
	return ExitPass
}

// UnmarshalJSON leaves both fields empty for an entry that is not such an object, so that the
// reporter can name the mock it refuses, and so that a leg, which does not look at the entries,
// is not stopped by one.
func (e *mockEndpoint) UnmarshalJSON(data []byte) error {
	type fields mockEndpoint
	if json.Unmarshal(data, (*fields)(e)) != nil {
		*e = mockEndpoint{}
	}
	return nil
}

// handOnMockEndpoints encodes, once per run, where the mocks of a standalone run listen
// (specification section 4). Inside a leg, and in a run without mocks, the variable stays absent.
// An error means the opening failed: a mock of the answer has no usable address.
func (r *reporter) handOnMockEndpoints() error {
	if r.env[envLegRunID] != "" || len(r.opened.Endpoints) == 0 {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(r.opened.Endpoints)) {
		if e := r.opened.Endpoints[name]; e.Protocol == "" || e.URL == "" {
			return fmt.Errorf("the core's answer gives no usable address for the mock %q, so no test was run. NEXT — check the core at %s: each mock of its answer needs a protocol and a url", name, envCoreURL)
		}
	}
	raw, err := json.Marshal(r.opened.Endpoints)
	if err != nil {
		return fmt.Errorf("%s could not be written, so the tests are not told where the mocks listen: %w", envMockEndpoints, err)
	}
	r.mockEnv = []string{envMockEndpoints + "=" + string(raw)}
	return nil
}

func (r *reporter) testRunURL() string {
	return r.coreURL + "/v1/test-runs/" + url.PathEscape(r.opened.TestRunID)
}

// runItem is one test item: start a step, hand its trace context to the test, finish the step.
func (r *reporter) runItem(ctx context.Context, it Item, id string, counts *Counts) {
	ss, ok := r.startItem(ctx, it, id)
	if !ok {
		return
	}
	out := r.runUnderScenario(ctx, it, append([]string{tracectx.EnvTraceparent + "=" + ss.Traceparent, tracectx.EnvBaggage + "=" + ss.Baggage}, r.mockEnv...))
	r.finishItem(ctx, it, id, ss, out, counts)
}

func (r *reporter) runPackage(ctx context.Context, batch PackageRunner, items []Item, seen map[string]bool, counts *Counts) {
	type startedItem struct {
		item Item
		id   string
		step stepStarted
	}
	started := make([]startedItem, 0, len(items))
	for _, it := range items {
		id := stepID(it, seen)
		if ss, ok := r.startItem(ctx, it, id); ok {
			started = append(started, startedItem{it, id, ss})
		}
	}
	if len(started) == 0 {
		return
	}
	runItems := make([]Item, 0, len(started))
	for _, si := range started {
		runItems = append(runItems, si.item)
	}
	outcomes := batch.RunPackage(ctx, runItems, r.mockEnv)
	for _, si := range started {
		out, ok := outcomes[si.item.Name]
		if !ok {
			out = Outcome{Result: ResultError, Failure: "the package run reported no result for " + si.item.display()}
		}
		r.finishItem(ctx, si.item, si.id, si.step, out, counts)
	}
}

func (r *reporter) startItem(ctx context.Context, it Item, id string) (stepStarted, bool) {
	display := it.display()
	var ss stepStarted
	status, err := r.call(ctx, http.MethodPost, r.testRunURL()+"/steps", r.opened.Credential, nil, startStepRequest{StepID: id, Name: display}, &ss)
	if err != nil || status != http.StatusCreated || ss.Traceparent == "" {
		r.refusals++
		r.logf("the step for %s was not started (status %d, error %v), so the test was not run and is not in the result.", display, status, err)
		return stepStarted{}, false
	}
	r.emit(ctx, "step.started", id, ss.CorrelationID, "step "+display+" started", "", nil)
	return ss, true
}

func (r *reporter) finishItem(ctx context.Context, it Item, id string, ss stepStarted, out Outcome, counts *Counts) {
	display := it.display()
	r.attachLog(ctx, id, ss.CorrelationID, display, out.Output)
	failure := ""
	if out.Result == ResultFail || out.Result == ResultError {
		failure = truncate(r.redact(out.Failure), maxFailureBytes)
		if strings.TrimSpace(failure) == "" {
			failure = "the test did not pass and left no output"
		}
	}
	ms := out.Duration.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	status, err := r.call(ctx, http.MethodPost, r.testRunURL()+"/step-results", r.opened.Credential, nil,
		stepResult{StepID: id, Result: out.Result, DurationMS: ms, Failure: failure}, nil)
	if err != nil || status/100 != 2 {
		r.refusals++
		r.logf("the result of step %s was not accepted (status %d, error %v).", display, status, err)
		return
	}
	counts.add(out.Result)
	r.emit(ctx, "step.finished", id, ss.CorrelationID, "step "+display+" finished: "+out.Result, out.Result, nil)
}

// attachLog stores what the test printed as log evidence of its step. The evidence is addressed by
// the SHA-256 of the exact bytes sent, which are the output with every credential removed (redacted
// first and cut afterwards, so a credential across the cut cannot leave a prefix).
func (r *reporter) attachLog(ctx context.Context, stepID, correlation, display, output string) {
	data := []byte(truncate(r.redact(output), maxEvidenceBytes))
	if len(data) == 0 {
		return
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	hdr := map[string]string{headerEvidenceKind: "log", headerStepID: stepID, "Content-Type": "text/plain; charset=utf-8"}
	status, _, err := r.send(ctx, http.MethodPut, r.testRunURL()+"/evidence/"+digest, r.opened.Credential, hdr, data)
	if err != nil || status/100 != 2 {
		r.refusals++
		r.logf("the log evidence of %s was not accepted (status %d, error %v).", display, status, err)
		return
	}
	r.emit(ctx, "evidence.stored", stepID, correlation, "log evidence stored for step "+display, "",
		&eventPayload{Redacted: true, Digest: "sha256:" + digest, Size: len(data)})
}

// emit posts one tests.event/v1 document. A refused event is counted and never fatal.
func (r *reporter) emit(ctx context.Context, kind, stepID, correlation, summary, outcome string, payload *eventPayload) {
	r.events++
	ev := event{
		Schema: "tests.event/v1", EventID: fmt.Sprintf("%s-evt-%04d", r.opened.TestRunID, r.events),
		At: time.Now().UTC().Format(timeLayout), RunID: r.opened.RunID, TestRunID: r.opened.TestRunID,
		StepID: stepID, CorrelationID: correlation, Kind: kind,
		Emitter: identity{Name: Name, Version: Version, Spec: SpecVersion},
		Summary: r.redact(truncateRunes(summary, maxSummaryRunes)), Outcome: outcome, Payload: payload,
	}
	status, err := r.call(ctx, http.MethodPost, r.testRunURL()+"/events", r.opened.Credential, nil, ev, nil)
	if err != nil || status/100 != 2 {
		r.refusals++
		r.logf("the event %s was not accepted (status %d, error %v).", kind, status, err)
	}
}

// finish emits run.closed, closes the test run, publishes the run result and prints its evidence line.
func (r *reporter) finish(ctx context.Context, counts Counts, started time.Time) int {
	verdict := counts.verdict()
	// Closing revokes the credential, so run.closed must come first (specification section 9).
	r.emit(ctx, "run.closed", "", "", "test run closed with verdict "+verdict, verdict, nil)
	req := closeRequest{
		Verdict: verdict, Counts: counts, StartedAt: started.Format(timeLayout), EndedAt: time.Now().UTC().Format(timeLayout),
		Adapter: identity{Name: Name, Version: Version, Spec: SpecVersion},
	}
	var rr runResult
	status, raw, err := r.do(ctx, http.MethodPost, r.testRunURL()+"/close", r.opened.Credential, nil, req)
	if err == nil && status == http.StatusOK {
		err = json.Unmarshal(raw, &rr)
	}
	if err != nil || status != http.StatusOK || rr.EvidenceLine == "" {
		r.logf("the core did not close the test run with a run result (status %d, error %v). NEXT — read the refusal above.", status, err)
		return ExitCore
	}
	if path := r.env[envResultFile]; path != "" {
		if err := os.WriteFile(path, append(bytes.TrimRight(raw, "\n"), '\n'), 0o600); err != nil {
			r.logf("the run result could not be written to %s: %v.", envResultFile, err)
			return ExitCore
		}
	}
	fmt.Fprintln(r.cfg.Stdout, rr.EvidenceLine)
	if r.refusals > 0 {
		r.logf("%d calls were refused or failed; the run result may not show every test.", r.refusals)
	}
	if verdict != ResultPass || r.refusals > 0 {
		return ExitFail
	}
	return ExitPass
}

// followSameCall follows a redirect only while it is still the call that was made. It does not
// follow one to another scheme or host and port than the first request's, so neither a credential
// nor a body leaves that address. Nor one that would turn a PUT or a POST into a GET: the answer
// to that GET would read as the success of a call that was never made.
func followSameCall(req *http.Request, via []*http.Request) error {
	first := via[0]
	if req.Method != first.Method || req.URL.Scheme != first.URL.Scheme || req.URL.Host != first.URL.Host {
		return http.ErrUseLastResponse
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// call sends a JSON request and decodes a JSON answer into out. A status of 300 or more is not an
// error: the status, or the refusal's message, is printed and the status returned. An out of type *refusal
// receives that refusal, and nothing of an accepted answer.
func (r *reporter) call(ctx context.Context, method, target, token string, hdr map[string]string, body, out any) (int, error) {
	status, raw, err := r.do(ctx, method, target, token, hdr, body)
	if err != nil {
		return status, err
	}
	if ref, ok := out.(*refusal); ok {
		if status >= 400 {
			_ = json.Unmarshal(raw, ref) // an answer that is no refusal document leaves ref empty; the status says it
		}
		return status, nil
	}
	if status < 400 && out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return status, fmt.Errorf("the answer to %s %s is not the document the specification describes: %w", method, redactURL(target), err)
		}
	}
	return status, nil
}

func (r *reporter) do(ctx context.Context, method, target, token string, hdr map[string]string, body any) (int, []byte, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
		hdr = withHeader(hdr, "Content-Type", "application/json")
	}
	return r.send(ctx, method, target, token, hdr, payload)
}

func withHeader(hdr map[string]string, k, v string) map[string]string {
	out := map[string]string{k: v}
	for hk, hv := range hdr {
		out[hk] = hv
	}
	return out
}

// send sends payload as the request body, whatever its bytes are, and returns the status and the answer.
func (r *reporter) send(ctx context.Context, method, target, token string, hdr map[string]string, payload []byte) (int, []byte, error) {
	reader := io.Reader(http.NoBody) // a request always has a body to read, so an in-process transport never meets a nil one
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, nil, errors.New(r.redact(err.Error()))
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, nil, errors.New(r.redact(err.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, errors.New(r.redact(err.Error()))
	}
	// 300 and up: a redirect that was not followed. Its new address comes from the answer and is not printed.
	if resp.StatusCode >= 300 {
		var ref refusal
		if resp.StatusCode >= 400 && json.Unmarshal(raw, &ref) == nil && ref.ReasonCode != "" {
			r.logf("refused [%s]: %s", ref.ReasonCode, ref.Message)
		} else {
			r.logf("the core answered %s %s with status %d", method, redactURL(target), resp.StatusCode)
		}
	}
	return resp.StatusCode, raw, nil
}

func (r *reporter) addSecret(s string) {
	if len(s) >= minSecretLen {
		r.secrets = append(r.secrets, s)
	}
}

// redact removes every credential the adapter has held from s.
func (r *reporter) redact(s string) string {
	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, redacted)
	}
	return s
}

// logf writes one line to the adapter's own error output, credentials removed.
func (r *reporter) logf(format string, args ...any) {
	fmt.Fprintln(r.cfg.Stderr, Name+": "+r.redact(fmt.Sprintf(format, args...)))
}

func (it Item) display() string {
	if it.Name == "" {
		return it.Package + " (package)"
	}
	return it.Package + "." + it.Name
}

// stepID is the item's step_id: its package and name, unique in the run. An id longer than the
// specification allows is cut and made unique again by a counter.
func stepID(it Item, seen map[string]bool) string {
	id := it.display()
	if rs := []rune(id); len(rs) > maxStepIDRunes {
		id = string(rs[:maxStepIDRunes-8])
	}
	base := id
	for n := 2; seen[id]; n++ {
		id = fmt.Sprintf("%s~%d", base, n)
	}
	seen[id] = true
	return id
}

func truncateRunes(s string, n int) string {
	if rs := []rune(s); len(rs) > n {
		return string(rs[:n-1]) + "…"
	}
	return s
}

// truncate cuts s to at most n bytes at a rune boundary and says so.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const mark = "\n…[truncated]"
	cut := n - len(mark)
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

func redactURL(u string) string {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		return u[:i]
	}
	return u
}
