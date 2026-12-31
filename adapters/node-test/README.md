# tests-node-test-reporter — the reporter for Node's built-in test runner

`tests-node-test-reporter` is a custom reporter for `node --test` (the `node:test` module). It
reports every test of a run to a Test Studio core, following the
[test runner specification v1](../../spec/TEST_RUNNER_V1.md), and writes the run result file the
core reads. Your tests stay plain `node:test` tests. You add one flag to the command that runs
them and set the address of the core.

Without a reporter like this one, a project whose tests are `node --test` can run green under the
core and still end with `error / no-run-result`: the core takes the verdict only from the run
result file, and nothing wrote it.

It is accepted by the conformance suite in [`conformance/`](../../conformance): see
[Checking it against the conformance suite](#checking-it-against-the-conformance-suite).

**Profile.** It works in the `live` profile of specification section 1.1: it starts a test's step
while the test file is still running and hands the step's `traceparent` to the test (see
[The helper for test authors](#the-helper-for-test-authors) for what "while" means here). It does
not claim the `import` profile.

## Install

It needs Node 26.13 or newer: that is the one version its tests have been run on, and the reporter
relies on fields of Node's test events (`testId`, `parentId`, `entryFile`, the `type` of an enqueued
test) whose presence on older versions has not been measured. From a checkout of this repository:

```
npm --prefix adapters/node-test install
npm --prefix adapters/node-test run build
```

The build writes `adapters/node-test/dist/`. Node takes a reporter by path, or by package name once
the package is installed in your project. Install it from the checkout (nothing is published to a
package index):

```
npm install --save-dev /path/to/adapters/node-test
```

## Run

Add one flag to the command that runs your tests:

```
node --test --test-reporter=/path/to/adapters/node-test/dist/index.js
```

or, once the package is installed in your project:

```
node --test --test-reporter=tests-node-test-reporter
```

Then run it as you always do, with the address of the core:

```
TEST_CORE_URL=<base URL of the core> npm test
```

The reporter writes nothing to its own destination, so `--test-reporter-destination` does not
matter for it. It prints one line to standard output at the end (the evidence line below) and its
own error lines to standard error.

### A project that already runs `node --import tsx --test`

The reporter is one more flag on the same command; `--import` and the reporter do not know about
each other:

```
node --import tsx --test --test-reporter=tests-node-test-reporter test/*.test.ts
```

The reporter itself is loaded as plain JavaScript from `dist/`, so it does not need `tsx`. (It is
tested with a stand-in `--import` module in this repository; `tsx` itself is not installed here and
was not run.)

### Keeping Node's own terminal reporter

Naming a reporter turns Node's default one off, so name the terminal reporter yourself, beside this
one. Each `--test-reporter` takes the `--test-reporter-destination` that follows it:

```
node --test \
  --test-reporter=spec --test-reporter-destination=stdout \
  --test-reporter=tests-node-test-reporter --test-reporter-destination=stderr \
  test/*.test.ts
```

### Where your mocks listen

Name the mocks your tests need in `TESTS_NODE_MOCKS`, separated by commas:

```
TESTS_NODE_MOCKS=sample-http TEST_CORE_URL=<base URL of the core> npm test
```

In a standalone run that asked for mocks, every test file finds `TESTS_MOCK_ENDPOINTS` in its
environment from its first line: one JSON object, mock name → `{"protocol", "url"}`, as the core
answered it, those two fields only. Your tests read this variable; `TESTS_NODE_MOCKS` is only how
you ask.

```ts
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { traceHeaders } from 'tests-node-test-reporter/tracectx';

test('calls its mock', async (t) => {
  const value = process.env['TESTS_MOCK_ENDPOINTS'];
  if (value === undefined) return t.skip('this run has no mock of its own');
  const mocks = JSON.parse(value) as Record<string, { protocol: string; url: string }>;
  const response = await fetch(mocks['sample-http']!.url, { headers: await traceHeaders(t) });
  assert.equal(response.ok, true);
});
```

Inside a leg, in a run without mocks, and when the run could not be opened, the variable is not
there (inside a leg `TESTS_NODE_MOCKS` is ignored: the leg has its mocks already). A
`TESTS_MOCK_ENDPOINTS` that the reporter's own process inherited is removed, so a test never sees
another run's addresses.

### The environment it reads

Both spellings of the core address and of the result file are read; the singular name comes first
and wins when both are set. The plural spelling is the one the specification names.

| variable | meaning |
|---|---|
| `TEST_CORE_URL`, `TESTS_CORE_URL` | base URL of the Test Studio core (required) |
| `TEST_RESULT_FILE`, `TESTS_RESULT_FILE` | file the run result is written to |
| `MOCKS_RUN_ID`, `MOCKS_RUN_TOKEN` | inside a Saphan Studio leg: attach to this run with this credential, never open a second one |
| `MOCKS_CORE_URL` | inside a leg: must name the same service as the core's answer, or the reporter refuses with `mocks-core-mismatch` |
| `TESTS_PROJECT` | optional: the project name a core that launched the test command records the launch under; the reporter sends it, unchanged, as the project of the test run (specification section 4, version 1.3) |
| `TESTS_RUN_TOKEN` | a test-run credential a parent process hands down; never put on a command line |
| `TESTS_NODE_MOCKS` | optional, a setting of this reporter: the names of the mocks a standalone run asks for, separated by commas; blanks around a name and empty entries are dropped |

**How the project is named.** The test run is opened under a project name of 1 to 128 characters.
The reporter takes, in this order: `TESTS_PROJECT` when it is set and not empty; else the `name` in
the `package.json` of the working directory; else the last part of the working directory's path.
`TESTS_PROJECT` is sent unchanged (a value longer than 128 characters is refused by the core). Any
other name is trimmed and cut to 128 characters, and it is never empty (a working directory with no
name, such as `/`, gives `unnamed-project`).

The credentials are read once, when Node loads the reporter (before it starts any test file), and
removed from the environment the test files inherit, so a test never sees one. Any credential the
reporter has held is replaced by `[redacted]` in every event, log, summary and message it sends or
prints.

The reporter also sets `TESTS_STEP_DIR` in the environment of the test files (see the helper below).

### Exit status

Node's own exit status is kept: a failed test fails the run. The reporter adds failures of its own,
and **it never swallows one**: when the core cannot be used it writes one plain line to standard
error and sets the exit status of the Node process to 1, even if every test passed.

```
tests-node-test-reporter: TEST_CORE_URL is not set (and neither is TESTS_CORE_URL), so there is no Test Studio core to report to. NEXT — set TEST_CORE_URL to the core's base URL.
```

The same happens when the core serves no version the reporter speaks (`v1`), when it refuses to
open or attach the test run (one line that names the core's refusal, and no second line), when it
refuses to close it, and when any call during the run was refused or failed (the line says how
many). The tests still run in these cases: a reporter cannot stop Node before it starts them.

### The result file when the core cannot be used

When there is no run result from the core (no address, an unreachable core, a refused version, a
refused open or close) and a result file is named, the reporter writes a small document there that
says `"verdict":"error"` and why. A missing file is read as "the tests did not run"; this document
says "the run could not be reported", and it is never `pass`. Its `schema` is
`tests.run-error/v1`, not `tests.run-result/v1`: it has no run to name, so it does not claim to be
a run result, and a reader that does not know it reads it as an invalid result, which is an error
too.

The same document is written when the core closed the run as `pass` but a test of the run is not
in what the core counted (below). The reporter then prints no evidence line and exits 1.

### A test whose step could not be started

The core counts only the steps it accepted, so a failing test whose start was refused or never
answered would leave the core's tally green. The reporter does not leave such a test out. When the
core refuses the start (a `4xx` answer is sent once and never again) or, after three attempts, gives
no answer, it starts the test again under a `step_id` of its own (the test's name with
` [start lost]`; when name and suffix together pass the 128 characters of a `step_id`, the id is cut
to 120 characters, so the suffix may be lost, and a `~` counter keeps the id unique) and finishes that step as `error`, with a failure text that names the lost
start and what the test itself ended with. If no step can be started for it either, or the core did not
accept a step's result, the reporter does not publish a `pass` from the core: it writes the error
document above instead. A test whose events carry no `testId` is handled the same way: it is
refused by name, not reported under its title, and the run is not published as `pass`.

## What it reports

For each test (one item per test, file and titles) it follows the order of the specification:

1. `GET /v1/spec`; it **refuses by name** when the core serves no version it speaks.
2. Opens a test run, or **attaches** to the leg's run when `MOCKS_RUN_ID` is set.
3. Starts one **step** for every test when Node says the test exists. The `step_id` is the file
   (relative to the working directory) and the titles of the test from the outermost one, joined
   with ` > ` and cut to printable ASCII (it travels in an HTTP header). Two tests with the same
   name get a `~2`, `~3` counter.
4. When a test ends, attaches its **evidence** (a log), finishes its step, and emits the events
   `step.started`, `step.finished`, `evidence.stored`, `run.opened` and, **before** closing,
   `run.closed`.
5. Closes the run with the tally the core accepted, writes the run result to the result file when
   one is named, and prints the result's evidence line on standard output.

How an outcome becomes a result:

| Node reports | result |
|---|---|
| passed | `pass` |
| skipped (`skip`) | `skip` |
| marked `todo` and passed | `pass` |
| marked `todo` and failed | `skip` (Node does not count it as a failure; the log records the error) |
| a failed assertion, or a thrown error | `fail`, with the error text |
| a test whose subtest failed | `fail`, naming the subtests (the subtests are steps of their own) |
| timed out | `error`, naming the timeout |
| a `before`, `beforeEach` or `after` hook failed (the body may never have run) | `error`, naming the hook |
| cancelled, or never reported a result because the run ended | `error`, saying so |
| a test file that cannot be loaded, or ends with a non-zero exit before any of its tests report | one extra step named `<file> > the file could not be run`, `error`, with what the file printed (standard output and standard error) |

A `describe` block is not a step; the tests inside it are, named `suite > test`. When a hook of the
suite fails, the tests inside it are reported as `error` steps, naming the hook. A skipped step
never fails a run, and a failed or errored one always does: the verdict is `error` if any step
errored, else `fail` if any failed, else `pass`.

### Evidence

Every step gets a **log**: the result, the duration, the failure text, and the `skip` and `todo`
reasons. Node's runner does not record screenshots, traces or per-test output, so nothing else is
uploaded. A log is cut at 1 MiB and has credentials removed first.

### The helper for test authors

The system under test must see the step's `traceparent` and `baggage`, so that a mock's event and
your test's step meet on one correlation id. A test asks for its own from the helper:

```ts
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { traceHeaders } from 'tests-node-test-reporter/tracectx';

test('lists orders', async (t) => {
  const response = await fetch(`${process.env.APP_URL}/orders`, { headers: await traceHeaders(t) });
  assert.equal(response.ok, true);
});
```

- `traceHeaders(t)` returns `{ traceparent, baggage }`, or `{}` when the tests do not run under the
  reporter, so the same tests run with or without it. `stepTrace(t)` returns the two values as an
  object, or `undefined`.
- Import the helper from `tests-node-test-reporter/tracectx`, never from the package root: loading
  the root is what prepares a run.
- It finds the test by the file Node started (`process.argv[1]`) and the test's `t.fullName`. When
  the test is defined in a file that Node did not start itself (a shared helper that calls `test`),
  pass the defining file: `traceHeaders(t, { file: import.meta.filename })`. Under
  `--test-isolation=none`, where every file shares one process, `process.argv[1]` is not the test
  file, so the default key misses: pass `{ file: import.meta.filename }` there, or treat that mode as
  unsupported.
- It waits up to 30 s (`timeoutMs` changes it) for the reporter to have started the step, and then
  fails with a message that names the test, rather than sending a request without a context.

## Checking it against the conformance suite

The sample project the suite runs it over is [`testdata/sample`](testdata/sample): a passing, a
failing and a skipped test, one whose hook fails before its body runs, and one that calls its mock
and is skipped when the run has none (5 items). The suite
starts its stubs on loopback, so this needs a host that allows listening on `127.0.0.1`, and the Go
toolchain to build the suite. From the repository root:

```
go -C conformance build -o /tmp/tests-conformance ./cmd/tests-conformance
npm --prefix adapters/node-test install
npm --prefix adapters/node-test run build
TESTS_NODE_MOCKS=sample-http /tmp/tests-conformance --items 5 --mock-endpoints --pass-env TESTS_NODE_MOCKS --mode standalone -- node --test --test-reporter=adapters/node-test/dist/index.js adapters/node-test/testdata/sample/sample.test.ts
TESTS_NODE_MOCKS=sample-http /tmp/tests-conformance --items 5 --mock-endpoints --pass-env TESTS_NODE_MOCKS --mode leg        -- node --test --test-reporter=adapters/node-test/dist/index.js adapters/node-test/testdata/sample/sample.test.ts
```

Both must exit 0 with every check `PASS`. `npm --prefix adapters/node-test test` builds the package
and runs all of its tests, including these two runs; the conformance test skips, naming itself,
where loopback or Go is missing, and fails when `TESTS_CONFORMANCE_REQUIRE_SOCKETS=1` is set.
`npm --prefix adapters/node-test run lint` and `run typecheck` are the other two gates.

## Honest limits

- **A test's step starts when Node says the test exists, which is while its file runs, not before.**
  Node runs each test file in a process of its own and tells the reporter about a test as the file
  sets it up. It tells the reporter that a test *started* only after the test has ended. So the
  reporter starts each step on the earlier "enqueued" event, and a test that calls `traceHeaders`
  waits for it. A test that does not call the helper runs and reports normally, but nothing
  carries its `traceparent` to the system under test. A test file that fails before it registers its
  tests has no tests to report; it is one `error` step.
- **A test is named by its titles, so two tests with the same file and titles share a trace
  context.** They are still two steps (the second gets a `~2` in its `step_id`), but the helper finds
  the later one's context for both.
- **A test with subtests is a step, and each subtest is a step.** Node marks a test failed when one
  of its subtests fails, so one failing subtest gives two `fail` steps, the subtest's and its
  parent's.
- **A `todo` test that fails is a `skip`.** The specification says a skip means the test chose not
  to run; a `todo` test runs, but Node does not count its failure, and the verdict follows Node.
- **Loading the reporter has effects.** It removes the credential variables from the process
  environment and creates a temporary directory (removed at the end of the run). That has to happen
  before the first test file starts, which is why it happens when Node loads the module.
- **With mocks, the test files start only after the run is opened.** The reporter opens it while
  Node loads the reporter's module, so loading the module opens the run, and Node starts no test
  file before the core has answered. A call is tried 3 times, each for at most 30 s, 250 ms and then
  500 ms apart: at most 90.75 s. A core that answers nothing costs that once. The opening is three
  calls in turn (the version, the open, the `run.opened` event), so the longest the start can wait is
  272.25 s. Without mocks, and inside a leg, the start does not wait.
- **With mocks under `--test-isolation=none`** the variable is there as well: the test files are
  loaded after the wait.
- **With `--watch`** the reporter is not loaded again: the one run stays open across the restarts,
  every restart finds the same addresses, and the mocks are not reset between them. Stopping the watch
  with Ctrl-C does not close that run; that is so without mocks too.
- **One test run per reporter named.** Each `node --test` command is its own run of the core. Naming
  this reporter twice in one command opens two runs; with `TESTS_NODE_MOCKS` only the first asks for
  mocks, and the tests are given its addresses.
- **A core that is down does not stop the tests.** They run, and the process exits non-zero.
- **Transport failures are retried; refusals are not.** A call that gets no answer or a `5xx` is
  tried up to 3 times, 250 ms and then 500 ms apart. A `4xx` refusal is a decision and is printed
  once, never sent again.
- **Mock scenarios are not controlled from the test.** The reporter does not call the Mock Studio
  core's `setScenario`; scenario control is not part of this version.
- **Not claimed:** the `import` profile (reading results after the run), and `announceCorrelation`
  (it is for protocols that cannot carry the headers).
