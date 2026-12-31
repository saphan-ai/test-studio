// The reporter of Node's test runner: it speaks the Test Studio test runner specification v1
// (spec/TEST_RUNNER_V1.md), profile `live`, and reports every test of a `node --test` run to a core.
import { mkdirSync, mkdtempSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { CoreClient, type Answer } from './client.ts';
import { buildLog, truncateBytes, type EvidenceItem } from './evidence.ts';
import { displayName, errorText, mapOutcome, stripAnsi, uniqueStepId, type ErrorLike, type Mapped, type TestEventData } from './outcome.ts';
import { projectName } from './project.ts';
import { ENV_STEP_DIR, stepKey } from './tracectx.ts';
import {
  ADAPTER_NAME,
  ADAPTER_VERSION,
  addResult,
  emptyCounts,
  encodeEndpoints,
  ENV_CORE_URL,
  ENV_LEG_RUN_ID,
  ENV_LEG_TOKEN,
  ENV_MOCK_ENDPOINTS,
  ENV_MOCKS_CORE_URL,
  ENV_NODE_MOCKS,
  ENV_RESULT_FILE,
  ENV_RUN_TOKEN,
  firstSet,
  HEADER_EVIDENCE_KIND,
  HEADER_SPEC_VERSION,
  HEADER_STEP_ID,
  SPEC_VERSION,
  timestamp,
  unusableMock,
  verdictOf,
  type Counts,
  type OpenedRun,
  type StepResultKind,
  type StepStarted,
  type TestsEvent,
} from './wire.ts';

const MAX_SUMMARY_CHARS = 512;
const MAX_FAILURE_BYTES = 8 << 10;
const MAX_STEP_NAME_CHARS = 128;
const MAX_FILE_OUTPUT_BYTES = 64 << 10;
const MIN_SECRET_LENGTH = 4;
const REDACTED = '[redacted]';

/** What the process looked like before the first test file started. */
interface Startup {
  env: Record<string, string>;
  stepDir: string;
  /** The mocks to ask the open for; none inside a leg, which has its mocks already. */
  mocks: string[];
}

/**
 * Runs when Node loads the reporter, which is before it starts any test file: the credentials are
 * read once and removed from the environment the test processes will inherit, and the directory
 * the tests read their trace context from is named in that environment. An inherited
 * TESTS_MOCK_ENDPOINTS is removed too: it holds the addresses of another run's mocks.
 */
function prepare(): Startup {
  const env: Record<string, string> = {};
  for (const [k, v] of Object.entries(process.env)) if (v !== undefined) env[k] = v;
  Reflect.deleteProperty(process.env, ENV_LEG_TOKEN);
  Reflect.deleteProperty(process.env, ENV_RUN_TOKEN);
  Reflect.deleteProperty(process.env, ENV_MOCK_ENDPOINTS);
  const asked = (env[ENV_NODE_MOCKS] ?? '').split(',').map((name) => name.trim()).filter((name) => name !== '');
  const mocks = (env[ENV_LEG_RUN_ID] ?? '') === '' ? asked : [];
  const stepDir = mkdtempSync(path.join(tmpdir(), 'tests-node-test-'));
  process.env[ENV_STEP_DIR] = stepDir;
  return { env, stepDir, mocks };
}

const startup = prepare();

/** One event of Node's test runner, as the reporter receives it. */
export interface RunnerEvent {
  type: string;
  data: unknown;
}

/** What the reporter knows about one test while the run goes on. */
interface Item {
  key: string;
  stepId: string;
  display: string;
  fullName: string;
  file: string;
  correlation: string;
  started: boolean;
  finished: boolean;
  /** The core refused or never answered the first start; the step runs under an id of its own and ends `error`. */
  lostStart: boolean;
}

/** A node of the tree of tests, kept so a test can be named by its ancestors. */
interface TreeNode {
  name: string;
  parent: string;
}

function truncateChars(text: string, max: number): string {
  const chars = [...text];
  return chars.length > max ? `${chars.slice(0, max - 1).join('')}…` : text;
}

/** The text of one output chunk of a test process. */
function chunkText(chunk: unknown): string {
  return typeof chunk === 'string' ? chunk : Buffer.isBuffer(chunk) ? chunk.toString('utf8') : '';
}

class Session {
  private readonly env: Record<string, string>;
  private readonly stepDir: string;
  private readonly mocks: readonly string[];
  private readonly secrets: string[] = [];
  private readonly client: CoreClient;
  private readonly items = new Map<string, Item>();
  private readonly tree = new Map<string, TreeNode>();
  private readonly usedIds = new Set<string>();
  private readonly reported = new Map<string, number>();
  private readonly output = new Map<string, string>();
  private readonly counts: Counts = emptyCounts();
  private queue: Promise<void> = Promise.resolve();
  private coreURL = '';
  /** What the last refused or failed call looked like, for the line that names it. */
  private lastFailure = '';
  private opened: OpenedRun | undefined;
  private project = '';
  private startedAt = timestamp();
  private events = 0;
  private refusals = 0;
  private fatal = false;
  /** Why the run could not be reported, for the result file when the core gave none. */
  private reason = '';
  private resultWritten = false;
  /** A test of the run is missing from, or wrong in, what the core holds: the core's `pass` cannot be trusted. */
  private compromised = false;
  /** How many lines the reporter has printed on its own error output. */
  private lines = 0;

  constructor(start: Startup, mocks: readonly string[]) {
    this.env = start.env;
    this.stepDir = start.stepDir;
    this.mocks = mocks;
    for (const name of [ENV_LEG_TOKEN, ENV_RUN_TOKEN]) this.addSecret(this.env[name]);
    this.client = new CoreClient({ redact: (s) => this.redact(s), say: (l) => this.say(l) });
    this.project = projectName(this.env, process.cwd());
    this.enqueue(() => this.begin());
  }

  /** Settles when the work queued so far is done; it never rejects, a failure is said and remembered. */
  settled(): Promise<void> {
    return this.queue;
  }

  /** Takes one event of the runner. It only queues work: the runner is never kept waiting for the core. */
  handle(event: RunnerEvent): void {
    const d = event.data as TestEventData;
    if ((event.type === 'test:enqueue' || event.type === 'test:pass' || event.type === 'test:fail') && !isFileEntry(d) && d.testId === undefined) {
      this.noTestId(event.type, d);
      return;
    }
    switch (event.type) {
      case 'test:enqueue':
        this.onEnqueue(d);
        break;
      case 'test:pass':
        this.onDone('pass', d);
        break;
      case 'test:fail':
        this.onDone('fail', d);
        break;
      case 'test:stdout':
      case 'test:stderr':
        this.onOutput(event.data as { file?: string; message?: unknown });
        break;
    }
  }

  /** Waits for the conversation, reports every test that never finished, closes the run and publishes the result. */
  async finish(): Promise<void> {
    await this.queue;
    await this.closeRun();
    if (!this.resultWritten) this.writeErrorResult();
    rmSync(this.stepDir, { recursive: true, force: true });
    if (this.refusals > 0) this.say(`${this.refusals} calls were refused or failed; the run result may not show every test.`);
    if (this.fatal || this.refusals > 0) process.exitCode = 1;
  }

  // ---- what the runner says ----

  /**
   * Node gave no `testId`, so two tests of one title cannot be told apart. A test is never reported under
   * its title alone: the run fails by name, and the core's verdict is not published if it says pass.
   */
  private noTestId(type: string, d: TestEventData): void {
    if (!this.compromised) {
      this.fail(`refused: the ${type} event for "${d.name}" has no testId, so this Node cannot tell two tests of one title apart and the test is not reported. NEXT — use a Node version that gives every test a testId (the one in package.json engines).`);
    }
    this.compromised = true;
  }

  private onEnqueue(d: TestEventData): void {
    if (isFileEntry(d)) return;
    const key = keyOf(d);
    this.tree.set(key, { name: d.name, parent: parentKeyOf(d) });
    if ((d as { type?: string }).type === 'suite') return;
    const item = this.register(d);
    this.enqueue(() => this.startItem(item));
  }

  private onDone(kind: 'pass' | 'fail', d: TestEventData): void {
    if (isFileEntry(d)) {
      this.onFileDone(kind, d);
      return;
    }
    const proc = procOf(d);
    this.reported.set(proc, (this.reported.get(proc) ?? 0) + 1);
    if (d.details.type === 'suite') {
      // A suite that failed only because a test of it failed adds nothing; one that failed on its own
      // (a hook of the suite, a cancellation) is an item the run could not judge.
      if (kind === 'fail' && d.details.error?.failureType !== 'subtestsFailed') {
        const item = this.register(d);
        this.enqueue(() => this.finishItem(item, mapOutcome(kind, d), d));
      }
      return;
    }
    const item = this.items.get(keyOf(d)) ?? this.register(d);
    this.enqueue(() => this.finishItem(item, mapOutcome(kind, d), d));
  }

  /** A test file that fails without any of its tests saying so is a file that could not be run. */
  private onFileDone(kind: 'pass' | 'fail', d: TestEventData): void {
    if (kind === 'pass') return;
    const reportedAny = (this.reported.get(procOf(d)) ?? 0) > 0;
    if (d.details.error?.failureType === 'subtestsFailed' && reportedAny) return;
    const file = d.file ?? d.name;
    const error = d.details.error as (ErrorLike & { exitCode?: number | null; signal?: string | null }) | undefined;
    const exit = error?.signal ? `killed by ${error.signal}` : error?.exitCode !== undefined && error.exitCode !== null ? `exit code ${error.exitCode}` : 'an error';
    const printed = stripAnsi(this.output.get(file) ?? '').trim();
    const failure = `the test file could not be run or ended with ${exit}${printed === '' ? '' : `: ${printed}`}`;
    const item = this.registerNamed(`file:${file}`, file, ['the file could not be run'], file, 'the file could not be run');
    const mapped: Mapped = { result: 'error', failure: truncateBytes(this.redact(failure), MAX_FAILURE_BYTES) };
    this.enqueue(() => this.finishItem(item, mapped, d));
  }

  private onOutput(d: { file?: string; message?: unknown }): void {
    const file = d.file ?? '';
    const have = this.output.get(file) ?? '';
    if (Buffer.byteLength(have) >= MAX_FILE_OUTPUT_BYTES) return;
    this.output.set(file, have + chunkText(d.message));
  }

  // ---- naming ----

  private titlesOf(key: string, own: string): string[] {
    const titles = [own];
    for (let parent = this.tree.get(key)?.parent; parent !== undefined && parent !== ''; parent = this.tree.get(parent)?.parent) {
      const node = this.tree.get(parent);
      if (node === undefined) break;
      titles.unshift(node.name);
    }
    return titles;
  }

  /** Makes the item of a test, once: the callbacks of a test may come before the core answers. */
  private register(d: TestEventData): Item {
    const key = keyOf(d);
    const known = this.items.get(key);
    if (known !== undefined) return known;
    if (!this.tree.has(key)) this.tree.set(key, { name: d.name, parent: parentKeyOf(d) });
    const titles = this.titlesOf(key, d.name);
    return this.registerNamed(key, d.file ?? d.name, titles, d.file ?? d.name, titles.join(' > '));
  }

  private registerNamed(key: string, file: string, titles: string[], traceFile: string, fullName: string): Item {
    const known = this.items.get(key);
    if (known !== undefined) return known;
    const display = displayName(file, titles);
    const item: Item = { key, stepId: uniqueStepId(display, this.usedIds), display, fullName, file: traceFile, correlation: '', started: false, finished: false, lostStart: false };
    this.items.set(key, item);
    return item;
  }

  // ---- the conversation with the core ----

  /** Runs one stage after the stages before it; a stage that throws makes the run fail, never vanish. */
  private enqueue(stage: () => Promise<void>): void {
    this.queue = this.queue.then(stage).catch((err: unknown) => {
      this.fail(`the reporter stopped: ${err instanceof Error ? err.message : String(err)}`);
    });
  }

  private async begin(): Promise<void> {
    await this.open();
  }

  /** Negotiates the version and opens (or attaches to) the test run. Returns false after saying why not. */
  private async open(): Promise<boolean> {
    const coreURL = firstSet(this.env, ENV_CORE_URL).replace(/\/+$/u, '');
    if (coreURL === '') {
      this.fail(`${ENV_CORE_URL[0]} is not set (and neither is ${ENV_CORE_URL[1]}), so there is no Test Studio core to report to. NEXT — set ${ENV_CORE_URL[0]} to the core's base URL.`);
      return false;
    }
    const spec = await this.client.send({ method: 'GET', url: `${coreURL}/v1/spec` });
    if (spec.status !== 200) {
      this.fail(`the core's GET /v1/spec could not be read (status ${spec.status}, error ${spec.error ?? 'none'}), so no version was agreed. NEXT — check ${ENV_CORE_URL[0]}.`);
      return false;
    }
    let versions: string[] = [];
    try {
      versions = (JSON.parse(spec.body) as { versions?: string[] }).versions ?? [];
    } catch {
      // An answer that is not a document names no version; the refusal below says so.
    }
    if (!versions.includes(SPEC_VERSION)) {
      this.fail(`refused: the core serves spec versions [${versions.join(', ')}] and this reporter speaks ${SPEC_VERSION}. NEXT — use a core that serves ${SPEC_VERSION}.`);
      return false;
    }
    this.coreURL = coreURL;
    return this.openRun();
  }

  private async openRun(): Promise<boolean> {
    const headers = { [HEADER_SPEC_VERSION]: SPEC_VERSION };
    const leg = this.env[ENV_LEG_RUN_ID] ?? '';
    const linesBefore = this.lines;
    const answer =
      leg === ''
        ? await this.client.send({ method: 'POST', url: `${this.coreURL}/v1/test-runs`, headers, json: { project: this.project, ...(this.mocks.length === 0 ? {} : { mocks: this.mocks }) } })
        : await this.client.send({ method: 'POST', url: `${this.coreURL}/v1/runs/${encodeURIComponent(leg)}/test-runs`, token: this.env[ENV_LEG_TOKEN] ?? '', headers, json: { project: this.project } });
    let opened: OpenedRun | undefined;
    try {
      opened = answer.status === 201 ? (JSON.parse(answer.body) as OpenedRun) : undefined;
    } catch {
      opened = undefined;
    }
    if (opened === undefined || !opened.test_run_id || !opened.credential) {
      if (this.lines > linesBefore) {
        // The client already printed the refusal, which names its reason: one line is enough.
        this.fatal = true;
        this.reason = this.reason || 'the core refused to open or attach the test run';
      } else {
        this.fail(`the core did not open or attach the test run (status ${answer.status}, error ${answer.error ?? 'none'}). NEXT — check ${ENV_CORE_URL[0]} and ${ENV_LEG_RUN_ID}.`);
      }
      return false;
    }
    this.addSecret(opened.credential);
    this.addSecret(opened.run_credential);
    const mocksEnv = (this.env[ENV_MOCKS_CORE_URL] ?? '').replace(/\/+$/u, '');
    const mocksAnswer = (opened.mocks_core_url ?? '').replace(/\/+$/u, '');
    if (leg !== '' && mocksEnv !== '' && mocksAnswer !== '' && mocksEnv !== mocksAnswer) {
      // Nothing was reported yet, and the specification says nothing is closed after this refusal.
      this.fail(`refused [mocks-core-mismatch]: ${ENV_MOCKS_CORE_URL} is ${mocksEnv} and the core's answer names ${mocksAnswer}, which must be one service. NEXT — start the leg again with matching endpoints.`);
      return false;
    }
    const unusable = this.mocks.length === 0 ? undefined : unusableMock(opened.endpoints);
    if (unusable !== undefined) {
      // Before `opened` is kept and the variable set: the tests run, and the core is sent nothing more.
      this.fail(`the core's answer gives no usable address for the mock ${unusable}, so the tests run without ${ENV_MOCK_ENDPOINTS}. NEXT — check the core at ${ENV_CORE_URL[0]}: each mock of its answer needs a protocol and a url.`);
      return false;
    }
    this.opened = opened;
    const endpoints = this.mocks.length === 0 ? undefined : encodeEndpoints(opened.endpoints);
    // The test processes start with the environment this process has then.
    if (endpoints !== undefined) process.env[ENV_MOCK_ENDPOINTS] = endpoints;
    await this.emit('run.opened', '', '', `test run opened for project ${this.project}`);
    return true;
  }

  /** Starts the step of a test and hands its trace context to the file the test reads it from. */
  private async startItem(item: Item): Promise<void> {
    if (item.started || this.opened === undefined) return;
    item.started = true;
    let started = await this.startStep(item.stepId, item.display);
    if (started === undefined) {
      // Section 6, ruling 3: the item is reported under a step_id of its own, as an error, never left out.
      this.refusals++;
      this.compromised = true;
      this.say(`the step for ${item.display} was not started (${this.lastFailure}); it is reported again under a step of its own, as an error.`);
      item.stepId = uniqueStepId(`${item.display} [start lost]`, this.usedIds);
      item.lostStart = true;
      started = await this.startStep(item.stepId, item.display);
      if (started === undefined) {
        this.refusals++;
        this.say(`no step could be started for ${item.display} (${this.lastFailure}), so the run is not reported as a pass.`);
        return;
      }
    }
    item.correlation = started.correlation_id;
    this.publishTrace(item, started);
    await this.emit('step.started', item.stepId, item.correlation, `step ${item.display} started`);
  }

  private async startStep(stepId: string, display: string): Promise<StepStarted | undefined> {
    const started = await this.post<StepStarted>('/steps', { step_id: stepId, name: truncateChars(display, MAX_STEP_NAME_CHARS) });
    return started === undefined || !started.traceparent ? undefined : started;
  }

  /** Writes the file the test reads its trace context from; written whole, then renamed into place. */
  private publishTrace(item: Item, started: StepStarted): void {
    mkdirSync(this.stepDir, { recursive: true });
    const target = path.join(this.stepDir, `${stepKey(item.file, item.fullName)}.json`);
    const partial = `${target}.partial`;
    writeFileSync(partial, JSON.stringify({ traceparent: started.traceparent, baggage: started.baggage }), { mode: 0o600 });
    renameSync(partial, target);
  }

  /** Finishes the step of a test whose result is known. */
  private async finishItem(item: Item, mapped: Mapped, d: TestEventData): Promise<void> {
    if (item.finished) return;
    await this.startItem(item);
    if (item.correlation === '') return;
    if (item.lostStart) {
      const lost: Mapped = { result: 'error', failure: `the core did not accept the start of this step, so its result is not trusted; the test itself ended ${mapped.result}${mapped.failure === '' ? '' : `: ${mapped.failure}`}` };
      await this.finishStep(item, lost, Math.max(0, Math.round(d.details.duration_ms)), this.logOf(item, lost, d));
      return;
    }
    await this.finishStep(item, mapped, Math.max(0, Math.round(d.details.duration_ms)), this.logOf(item, mapped, d));
  }

  /** Attaches the log, finishes the step and emits its events. */
  private async finishStep(item: Item, mapped: Mapped, durationMs: number, lines: readonly string[]): Promise<void> {
    item.finished = true;
    await this.attach(item, buildLog(lines, (s) => this.redact(s)));
    const failure = mapped.result === 'fail' || mapped.result === 'error' ? truncateBytes(this.redact(mapped.failure), MAX_FAILURE_BYTES) : '';
    const accepted = await this.post('/step-results', { step_id: item.stepId, result: mapped.result, duration_ms: durationMs, ...(failure === '' ? {} : { failure }) });
    if (accepted === undefined) {
      this.refusals++;
      this.compromised = true; // the core holds a started step with no result, or none: its tally leaves this test out
      this.say(`the result of step ${item.display} was not accepted (${this.lastFailure}).`);
      return;
    }
    addResult(this.counts, mapped.result);
    await this.emit('step.finished', item.stepId, item.correlation, `step ${item.display} finished: ${mapped.result}`, mapped.result);
  }

  private async attach(item: Item, ev: EvidenceItem): Promise<void> {
    const answer = await this.client.send({
      method: 'PUT',
      url: `${this.testRunURL()}/evidence/${ev.digest}`,
      token: this.opened?.credential ?? '',
      headers: { [HEADER_EVIDENCE_KIND]: ev.kind, [HEADER_STEP_ID]: item.stepId, 'Content-Type': 'application/octet-stream' },
      bytes: ev.bytes,
    });
    if (Math.floor(answer.status / 100) !== 2) {
      this.refusals++;
      this.say(`the ${ev.kind} evidence "${ev.name}" of ${item.display} was not accepted (${describeAnswer(answer)}).`);
      return;
    }
    await this.emit('evidence.stored', item.stepId, item.correlation, `${ev.kind} evidence stored for step ${item.display}`, undefined, { redacted: true, digest: `sha256:${ev.digest}`, size: ev.bytes.byteLength });
  }

  private logOf(item: Item, mapped: Mapped, d: TestEventData): string[] {
    const out: string[] = [`test: ${item.display}`, `result: ${mapped.result} (duration ${d.details.duration_ms} ms)`];
    if (mapped.failure !== '') out.push(`failure: ${mapped.failure}`);
    if (d.skip !== undefined && d.skip !== false) out.push(`skipped${typeof d.skip === 'string' ? `: ${d.skip}` : ''}`);
    if (d.todo !== undefined && d.todo !== false) {
      out.push(`todo${typeof d.todo === 'string' ? `: ${d.todo}` : ''}`);
      const text = errorText(d.details.error);
      if (text !== '') out.push(`failure of a todo test, which Node does not count as a failure: ${text}`);
    }
    return out.map(stripAnsi);
  }

  /** Reports every test that never finished, emits run.closed, closes the run and publishes the result. */
  private async closeRun(): Promise<void> {
    if (this.opened === undefined) return;
    for (const item of this.items.values()) {
      if (item.finished || item.correlation === '') continue; // an item whose step was never accepted has nothing to finish
      const never: Mapped = { result: 'error', failure: 'the test never reported a result: the run ended before it finished' };
      await this.finishStep(item, never, 0, [`test: ${item.display}`, `result: error`, `failure: ${never.failure}`]);
    }
    const verdict = verdictOf(this.counts);
    // Closing revokes the credential, so run.closed must come first (specification section 9.2).
    await this.emit('run.closed', '', '', `test run closed with verdict ${verdict}`, verdict);
    const answer = await this.client.send({
      method: 'POST',
      url: `${this.testRunURL()}/close`,
      token: this.opened.credential,
      json: { verdict, counts: this.counts, started_at: this.startedAt, ended_at: timestamp(), adapter: { name: ADAPTER_NAME, version: ADAPTER_VERSION, spec: SPEC_VERSION } },
    });
    let evidenceLine: string | undefined;
    let coreVerdict: string | undefined;
    try {
      const doc = answer.status === 200 ? (JSON.parse(answer.body) as { evidence_line?: string; verdict?: string }) : undefined;
      evidenceLine = doc?.evidence_line;
      coreVerdict = doc?.verdict;
    } catch {
      evidenceLine = undefined;
    }
    if (this.compromised && evidenceLine !== undefined && evidenceLine !== '' && coreVerdict !== 'fail' && coreVerdict !== 'error') {
      // The core counts only the steps it accepted, so after a lost test its `pass` says nothing about the run.
      this.fail('the core closed the run as a pass, but a test of the run is not in what it counted, so that result is not published. NEXT — read the lines above that name the test, and run again.');
      return;
    }
    if (evidenceLine === undefined || evidenceLine === '') {
      this.fail(`the core did not close the test run with a run result (status ${answer.status}, error ${answer.error ?? 'none'}). NEXT — read the refusal above.`);
      return;
    }
    const resultFile = firstSet(this.env, ENV_RESULT_FILE);
    if (resultFile !== '') {
      try {
        writeFileSync(resultFile, `${answer.body.trimEnd()}\n`, { mode: 0o600 });
        this.resultWritten = true;
      } catch (err) {
        this.fail(`the run result could not be written to ${ENV_RESULT_FILE[0]}: ${err instanceof Error ? err.message : String(err)}.`);
      }
    } else {
      this.resultWritten = true;
    }
    process.stdout.write(`${evidenceLine}\n`);
  }

  /**
   * The core gave no run result, so the file the core reads gets a document that says `error` and
   * why, rather than none: a missing file is read as "the tests did not run", and a run that could
   * not be reported must never be read as a pass. It carries a schema of its own, `tests.run-error/v1`,
   * because it is not a `tests.run-result/v1` document (it may have no run to name); a reader that does
   * not know it reads it as an invalid result, which is an error as well.
   */
  private writeErrorResult(): void {
    const resultFile = firstSet(this.env, ENV_RESULT_FILE);
    if (resultFile === '') return;
    const reason = this.reason === '' ? 'the run was not reported to a core' : this.reason;
    try {
      writeFileSync(resultFile, `${JSON.stringify({ schema: 'tests.run-error/v1', verdict: 'error', adapter: { name: ADAPTER_NAME, version: ADAPTER_VERSION, spec: SPEC_VERSION }, reason: this.redact(reason) })}\n`, { mode: 0o600 });
    } catch (err) {
      this.say(`the error result could not be written to ${ENV_RESULT_FILE[0]}: ${err instanceof Error ? err.message : String(err)}.`);
    }
  }

  // ---- small helpers ----

  private testRunURL(): string {
    return `${this.coreURL}/v1/test-runs/${encodeURIComponent(this.opened?.test_run_id ?? '')}`;
  }

  /** Posts a JSON document under the test run and returns the answer's document, or undefined on a refusal. */
  private async post<T>(suffix: string, body: unknown): Promise<T | undefined> {
    const answer = await this.client.send({ method: 'POST', url: `${this.testRunURL()}${suffix}`, token: this.opened?.credential ?? '', json: body });
    if (Math.floor(answer.status / 100) !== 2) {
      this.lastFailure = describeAnswer(answer);
      return undefined;
    }
    try {
      return (answer.body === '' ? {} : JSON.parse(answer.body)) as T;
    } catch {
      this.lastFailure = 'the answer is not a document';
      return undefined;
    }
  }

  /** Emits one tests.event/v1 document. A refused event is counted and never fatal. */
  private async emit(kind: string, stepId: string, correlation: string, summary: string, outcome?: StepResultKind, payload?: TestsEvent['payload']): Promise<void> {
    if (this.opened === undefined) return;
    this.events += 1;
    const event: TestsEvent = {
      schema: 'tests.event/v1',
      event_id: `${this.opened.test_run_id}-evt-${String(this.events).padStart(4, '0')}`,
      at: timestamp(),
      run_id: this.opened.run_id,
      test_run_id: this.opened.test_run_id,
      kind,
      emitter: { name: ADAPTER_NAME, version: ADAPTER_VERSION, spec: SPEC_VERSION },
      summary: truncateChars(this.redact(summary), MAX_SUMMARY_CHARS),
    };
    if (stepId !== '') event.step_id = stepId;
    if (correlation !== '') event.correlation_id = correlation;
    if (outcome !== undefined) event.outcome = outcome;
    if (payload !== undefined) event.payload = payload;
    if ((await this.post('/events', event)) === undefined) {
      this.refusals++;
      this.say(`the event ${kind} was not accepted (${this.lastFailure}).`);
    }
  }

  private addSecret(secret: string | undefined): void {
    if (secret !== undefined && secret.length >= MIN_SECRET_LENGTH) this.secrets.push(secret);
  }

  /** Removes every credential the reporter has held from text. */
  private redact(text: string): string {
    let out = text;
    for (const s of this.secrets) out = out.split(s).join(REDACTED);
    return out;
  }

  /** One plain line on the reporter's own error output, credentials removed. */
  private say(line: string): void {
    this.lines++;
    process.stderr.write(`${ADAPTER_NAME}: ${this.redact(line)}\n`);
  }

  /** Says why the run cannot be reported, and makes the run exit non-zero. */
  private fail(line: string): void {
    this.fatal = true;
    if (this.reason === '') this.reason = line;
    this.say(line);
  }
}

function describeAnswer(answer: Answer): string {
  return answer.status === 0 ? `no answer: ${answer.error ?? 'unknown error'}` : `status ${answer.status}`;
}

/** The entry of a whole test file: the runner reports a file as a test of its own, named by its path. */
function isFileEntry(d: TestEventData): boolean {
  // The name is the path as it was given on the command line, the file is that path made absolute.
  return d.entryFile === undefined && d.nesting === 0 && d.file !== undefined && (d.name === d.file || path.resolve(d.name) === d.file);
}

/** The test process an event comes from: a file entry has the file itself, a test its entry file. */
function procOf(d: TestEventData): string {
  return d.entryFile ?? d.file ?? '';
}

/** Test ids repeat from one test process to the next, so a test is known by its process and id. */
function keyOf(d: TestEventData): string {
  // Never the title: `handle` refuses an event that has no testId before it gets here.
  return `${procOf(d)}|${String(d.testId)}`;
}

function parentKeyOf(d: TestEventData): string {
  return d.parentId === undefined || d.parentId === 0 ? '' : `${procOf(d)}|${d.parentId}`;
}

/**
 * A run that asks for mocks is opened while Node loads this module, and the load waits for it: Node
 * starts no test file before, so every one of them finds the mocks' addresses in its environment.
 */
let waiting: Session | undefined;
if (startup.mocks.length > 0) {
  waiting = new Session(startup, startup.mocks);
  await waiting.settled();
}

/** The reporter Node calls: it takes the stream of events and reports each test as it ends. */
export default async function* reporter(source: AsyncIterable<RunnerEvent>): AsyncGenerator<string, void> {
  // The run opened above belongs to the first call; a reporter named again opens its own, without mocks.
  const session = waiting ?? new Session(startup, []);
  waiting = undefined;
  try {
    for await (const event of source) session.handle(event);
  } finally {
    await session.finish();
  }
}
