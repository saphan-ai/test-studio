# tests-go-test — the Go test runner adapter

`tests-go-test` runs the tests of a Go package with the ordinary `go test` and reports every test
to a Test Studio core, following the [test runner specification v1](../../spec/TEST_RUNNER_V1.md).
Your tests stay plain Go tests. It uses the standard library only; the module's single dependency
(a JSON Schema validator) is used by its tests and nothing else.

It is accepted by the conformance suite in [`conformance/`](../../conformance): see
[Checking it against the conformance suite](#checking-it-against-the-conformance-suite).

## Install

```
go install github.com/saphan-ai/test-studio/adapters/go-test/cmd/tests-go-test@latest
```

This needs Go 1.26 or newer (the `go` directive of `go.mod`).

## Run

```
TESTS_CORE_URL=<base URL of the core> tests-go-test ./...
```

```
tests-go-test [-project NAME] [-mock NAME]... [-scenarios FILE] [-per-package] [packages] [-- go test flags]
```

- `packages` are `go test` package patterns; the default is `.`.
- `-project` names the project the core records (default: the Go module path). When `TESTS_PROJECT`
  is set and not empty, that value is sent unchanged as the project, over `-project`.
- `-mock` asks for a mock when a standalone test run is opened; repeat it for several.
- `-scenarios` names a file that says which mock scenario a test needs; see
  [Declare a mock scenario](#declare-a-mock-scenario). Without it no mock is controlled.
- `-per-package` starts one `go test -json` process per listed package and still reports each
  top-level test as its own step. Use it for large test suites when process startup dominates.
  Tests in the same package now share `TestMain`, `init` and process state. They receive no
  per-test `traceparent` or `baggage`, so tests using `tracectx` to correlate requests with their
  individual steps need the default mode.
- Everything after `--` is added to every `go test` the adapter starts, for example
  `tests-go-test ./... -- -race -tags integration`.
- **Refused flags.** `-run`, `-skip`, `-count`, `-list` and `-json` (also as `-test.run` and so on,
  with `-` or `--`, with or without `=value`) are refused after `--`: the adapter runs each test
  once and reads the result itself, so one of these would make it report a result
  the test did not have (`-count=3` hides a failure on an earlier repetition; `-run X` turns every
  other listed test into an error). The refusal names the flag, ends the run with exit `2` and
  never reaches the core. To run fewer tests, name fewer packages. Anything after `-args` goes to
  the test binary and is not looked at.
- **Where a failure's text is.** The adapter does not print the tests' output. What a test prints is
  uploaded to the core as `log` evidence of its step, and a failure's text is the step's result in
  the core; the terminal shows only the evidence line. To read a failure, open the run in the core,
  or run that one test with plain `go test -run '^TestName$' ./pkg`.

What it does, in the order the specification gives:

1. `GET /v1/spec`; it **refuses by name** (exit 2) when the core serves no version it speaks (`v1`).
2. Lists the tests with `go test -list`. Test, example and fuzz functions are items; a benchmark is
   not. A package that does not build is one item that reports `error` with the compiler's output,
   so a broken package is never a silent absence.
3. Opens a test run, or **attaches** to the leg's run when `MOCKS_RUN_ID` is set (it never opens a
   second run inside a leg).
4. For each test: starts a step (`step_id` is `<package>.<TestName>`), starts the test with the
   step's trace context in its environment in the default mode, attaches what the test printed as `log` evidence,
   finishes the step with `pass`, `fail`, `error` or `skip`, a duration and, for a failure, text.
   A test that panics, or that never reports a result, is `error`; a failed assertion is `fail`.
5. Emits `run.opened`, `step.started`, `step.finished`, `evidence.stored` and, **before** closing,
   `run.closed`; closes the run; writes the run result to `TESTS_RESULT_FILE` when set; prints the
   evidence line on standard output.

Exit status: `0` all tests passed or were skipped; `1` the verdict is `fail` or `error`, or a call
to the core was refused; `2` it did not start (no `TESTS_CORE_URL`, no tests, a version the core does
not serve, or inside a leg `MOCKS_CORE_URL` and the attach answer name different Mock Studio cores:
`mocks-core-mismatch`); `3` the core could not be reached or would not open or close the run.

### The environment it reads

| variable | meaning |
|---|---|
| `TESTS_CORE_URL` | base URL of the Test Studio core (required) |
| `TESTS_RESULT_FILE` | file the run result is written to |
| `TESTS_PROJECT` | optional: the project name a core that launched the test command records the launch under; when set and not empty it is sent unchanged as the test run's project, over `-project` (specification 1.3, section 4) |
| `MOCKS_RUN_ID`, `MOCKS_RUN_TOKEN` | inside a Saphan Studio leg: attach to this run with this credential |
| `MOCKS_CORE_URL` | inside a leg: must name the same service as the attach answer's `mocks_core_url`, or the adapter refuses with `mocks-core-mismatch` |

The credential never reaches a command line, an event, a summary, the run result or the adapter's
own output: the credentials of the environment (`MOCKS_RUN_TOKEN`, `TESTS_RUN_TOKEN`) are removed
from the environment of every `go test` it starts, and any credential it has held is replaced by
`[redacted]` in failure text, evidence and messages before they are sent or printed.

## Where your mocks listen

In a standalone run that asked for mocks (`-mock`), every `go test` process the adapter starts finds
`TESTS_MOCK_ENDPOINTS`, with or without `-per-package`: one JSON object, mock name →
`{"protocol", "url"}`, as the core answered it, those two fields only.

```go
var mocks map[string]struct{ Protocol, URL string }
if err := json.Unmarshal([]byte(os.Getenv("TESTS_MOCK_ENDPOINTS")), &mocks); err != nil {
	t.Skip("no mock of this run to call: ", err)
}
resp, err := http.Get(mocks["sample-http"].URL)
```

Inside a leg, and in a run without mocks, the variable is not there. A `TESTS_MOCK_ENDPOINTS` that the
adapter itself inherited is removed, so a test never sees another run's addresses.

## Declare a mock scenario

A test that needs a mock to behave in a certain way says so in one file, which you name with
`-scenarios FILE`:

```json
{
  "scenarios": [
    { "test": "example.com/shop/orders.TestSlowPayment",
      "scenario": { "mock": "sample-http", "settings": { "delay_ms": 5 } } }
  ]
}
```

- `test` is the step's name as the adapter reports it: `<package>.<TestName>`, with the full import
  path of the package. A test has at most one entry.
- `mock` is the mock's name. `settings` maps a setting's name to any JSON value and is sent as
  written: the Mock Studio core checks it against the mock's manifest, the adapter does not.
- Standalone, the run must hold the mock, so ask for it too: `-mock sample-http`.

```
TESTS_CORE_URL=<base URL of the core> tests-go-test -scenarios mock-scenarios.json -mock sample-http ./...
```

For a test with an entry the adapter starts the step, sets the scenario through the Mock Studio
core (`setScenario`), runs the test, and resets the run's mocks (`resetRun`). The test is not told
the credential this takes.

**A reset touches every mock of the run.** It puts all of them back to their defaults, not only the
one that was set, including a setting that something else made in the same run.

Refused with exit `2`, naming the entry (or the file):

- before anything is sent to the core: a file that cannot be read; JSON that does not parse, has an
  unknown field or text after its end; an entry without `test`, `mock` or at least one setting; a
  mock name that does not match `^[a-z0-9][a-z0-9-]{1,62}$`; two entries for one test; `-scenarios`
  together with `-per-package`, which gives the adapter no moment between two tests;
- after the tests are listed and before a test run is opened: an entry whose package was listed and
  holds no such test; standalone, an entry whose mock was not asked for with `-mock`.

An entry whose package was not listed, or could not be listed, is **not** refused, so one file
serves a run of one package out of many. One line on the error output says the entry was not used.

A test's step finishes `error`, and the failure text says why, when:

- its scenario could not be set (the core refused, the answer was lost, or there is no
  `mocks_core_url` or run credential). The test is not run: it never runs as if the scenario held;
- an earlier reset failed. The mocks are then in an unknown state, so no later test is run, and the
  failure text names the test after which the reset failed. The reset is not sent again.

A refused or lost mock call also makes the exit status non-zero.

A redirect of any call the adapter makes, to either core, is followed only within the same scheme,
host and port, and only while the method stays the same. Any other redirect counts as a refused
call, so neither a credential nor a request body leaves the address that was called.

## The helper for test authors: `tracectx`

The system under test must see the step's `traceparent` and `baggage`, so that a mock's event and
your test's step meet on one correlation id. The adapter puts them in the test's environment;
the package `github.com/saphan-ai/test-studio/adapters/go-test/tracectx` puts them on a request:

```go
req, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/orders/42", nil)
if !tracectx.Apply(req) {
	t.Fatal("not running under tests-go-test")
}
resp, err := http.DefaultClient.Do(req)
```

- `tracectx.Apply(req)` sets both headers and reports whether the test is running under the adapter.
- `tracectx.Transport(base)` wraps a transport so every request of a client carries them.
- `tracectx.Get()` returns the two values, for code that builds its own requests.

Under a plain `go test` the helper does nothing (`Apply` returns `false`), so the same tests run
with or without the adapter. The environment variables are `TESTS_STEP_TRACEPARENT` and
`TESTS_STEP_BAGGAGE`.

## Checking it against the conformance suite

The sample project the suite runs it over is [`testdata/sample`](testdata/sample): a passing, a
failing and a skipped test, one that calls `$TESTS_CONFORMANCE_SUT_URL` through `tracectx`, and one
that calls its mock at the address in `TESTS_MOCK_ENDPOINTS` (5 items);
[`mock-scenarios.json`](testdata/sample/mock-scenarios.json) beside it declares the scenario of the
test that calls the system under test. The suite starts its stubs on loopback, so this needs a host that allows listening on
`127.0.0.1`. From the repository root:

```
go -C conformance build -o /tmp/tests-conformance ./cmd/tests-conformance
go -C adapters/go-test build -o /tmp/tests-go-test ./cmd/tests-go-test
cd adapters/go-test
/tmp/tests-conformance --items 5 --mode standalone --mock-endpoints -- /tmp/tests-go-test -scenarios testdata/sample/mock-scenarios.json -mock sample-http ./testdata/sample
/tmp/tests-conformance --items 5 --mode leg        --mock-endpoints -- /tmp/tests-go-test -scenarios testdata/sample/mock-scenarios.json -mock sample-http ./testdata/sample
```

Both must exit 0 with every check `PASS`. `go -C adapters/go-test test ./suite/ -count=1` does the
same from a test; it skips, naming itself, where loopback is denied, and fails when
`TESTS_CONFORMANCE_REQUIRE_SOCKETS=1` is set.

The suite's sample test calls a stand-in system with per-test trace context. With `-per-package`,
that sample test cannot supply the context, and neither can the one that calls its mock; the
`traceparent-to-sut`, `sample-composition` and `mock-endpoints-handed-on` checks fail. This mode still reports a separate step and log for each test, but it is not suitable
for that conformance sample or tests that require per-test correlation.

## Honest limits

- **Default: one process per test.** A `go test -json` run alone cannot give each test its own
  `traceparent`: the tests are already running when their events stream out. So the adapter
  starts every test itself, `go test -run '^Name$'` once per item. The cost is one `go test`
  start (link and launch of the test binary; the build itself is cached) per test, and
  `TestMain`, package `init` and any setup run once per test rather than once per package. A test
  that depends on another test having run first, or on state a previous test left behind, will
  not work under the adapter.
- **Package mode: one process per package.** `-per-package` gives up per-test trace context in
  exchange for fewer `go test` launches. The steps, results and log evidence remain per test.
  If that process ends before a test starts (including a panic, exit, timeout or `-failfast`),
  the adapter runs that test individually to report its own result. Log evidence is capped per test.
  A package build failure is one `error` step with compiler output. A test that starts but never
  reports a verdict is `error`. Tests may now depend on process state left by earlier tests.
- **What that costs, measured** (go1.26, darwin/arm64, 2026-10-30): about 0.35 s per item for a
  trivial test with a warm build cache (two runs of one test), and about 2 s per item over a nine-test
  run of two packages that included the first links. Budget on the order of a second per test, so
  a package of 1,000 tests adds several minutes; your own figure is `time tests-go-test ./pkg`
  divided by the number of tests.
- **`-timeout` applies to each process.** In the default mode that is one test; with
  `-per-package` it is the whole package. A test killed at its timeout is reported `error`, and
  its panic text (`test timed out`) is in the failure text and log evidence.
- **Only top-level tests are items.** A subtest is part of its parent: it is not a step of its own,
  and a failing subtest fails the parent step with the subtest's output as the failure text.
- **Default mode runs tests one after another.** In package mode, top-level `t.Parallel` tests
  can overlap inside the package's one test binary. Packages themselves run in sequence.
- **A test does not control mocks while it runs.** The credentials stay with the adapter, so a Go
  test cannot call the Mock Studio core's `setScenario` through this adapter. What it can do is
  [declare one scenario](#declare-a-mock-scenario) that holds for the whole test, in the default
  mode only.
- **A run stopped by hand does not reset the mocks.** After an interrupt during a test with a
  scenario, that setting may still hold in the run.
- **Inside a leg the adapter does not tell a test the URL of its mock.** `TESTS_MOCK_ENDPOINTS` is set
  in a standalone run only; in a leg your test has to get the address some other way, for example from
  the leg's environment.
- A line that a test prints and that looks like a test name can be mistaken for one while listing;
  keep `TestMain` and `init` quiet.
