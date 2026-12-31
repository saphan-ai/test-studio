// The reporter, run by Playwright itself over small projects against an in-process core.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { existsSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import http from 'node:http';
import type { AddressInfo } from 'node:net';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { after, before, describe, test } from 'node:test';
import { LEG_TOKEN, startFakeCore, type FakeCore, type OpenAnswer, type RecordedStep } from './fakecore.ts';

const packageDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const playwright = path.join(packageDir, 'node_modules', '.bin', 'playwright');
/** Longest a Playwright run of a fixture may take. */
const RUN_LIMIT_MS = 120_000;

interface Run {
  code: number | null;
  stdout: string;
  stderr: string;
}

/** Runs one fixture project with exactly the given environment (plus the host's PATH, HOME and TMPDIR). */
function runFixture(name: string, env: Record<string, string>, extraArgs: string[] = []): Promise<Run> {
  const hostEnv: Record<string, string> = {};
  for (const k of ['PATH', 'HOME', 'TMPDIR']) {
    const v = process.env[k];
    if (v !== undefined) hostEnv[k] = v;
  }
  return new Promise((resolve, reject) => {
    const child = spawn(playwright, ['test', '--config', path.join(packageDir, 'test', 'fixtures', name, 'playwright.config.ts'), ...extraArgs], {
      cwd: packageDir, env: { ...hostEnv, ...env }, stdio: ['ignore', 'pipe', 'pipe'],
    });
    let stdout = '';
    let stderr = '';
    child.stdout.on('data', (c: Buffer) => (stdout += c.toString('utf8')));
    child.stderr.on('data', (c: Buffer) => (stderr += c.toString('utf8')));
    const timer = setTimeout(() => child.kill('SIGKILL'), RUN_LIMIT_MS);
    child.on('error', reject);
    child.on('close', (code) => {
      clearTimeout(timer);
      resolve({ code, stdout, stderr });
    });
  });
}

function stepNamed(core: FakeCore, part: string): RecordedStep {
  const found = [...core.steps.values()].find((s) => s.stepId.endsWith(` > ${part}`));
  assert.ok(found, `no step whose id ends with "${part}" among ${[...core.steps.keys()].join(' | ')}`);
  return found;
}

describe('a run against a core', () => {
  let core: FakeCore;
  before(async () => {
    core = await startFakeCore();
  });
  after(async () => {
    await core.close();
  });

  test('every outcome is reported as the result it is, and a failure makes the run exit non-zero', async () => {
    const run = await runFixture('outcomes', { TESTS_CORE_URL: core.url });
    assert.notEqual(run.code, 0, `Playwright must exit non-zero when a test failed:\n${run.stdout}${run.stderr}`);
    const expected: Array<[string, string]> = [
      ['passes', 'pass'],
      ['fails an assertion', 'fail'],
      ['is skipped', 'skip'],
      ['times out', 'error'],
      ['is expected to fail and does', 'pass'],
      ['is expected to fail and passes', 'fail'],
      ['has a step', 'pass'],
    ];
    assert.equal(core.steps.size, expected.length);
    for (const [part, result] of expected) {
      assert.equal(stepNamed(core, part).result, result, `step "${part}"`);
    }
    assert.match(stepNamed(core, 'fails an assertion').failure ?? '', /toBe/u);
    assert.match(stepNamed(core, 'times out').failure ?? '', /timed out/u);
    assert.equal(core.closed.length, 1);
    assert.deepEqual(core.closed[0]?.['counts'], { total: 7, passed: 3, failed: 2, errored: 1, skipped: 1 });
    assert.equal(core.closed[0]?.['verdict'], 'error');
    assert.match(run.stdout, /^- evidence: test-studio-run run-fake0001\/tr-fake0001 verdict=error /mu);
  });

  test('every step has a log, and a test.step becomes an event of its own', () => {
    for (const step of core.steps.values()) {
      assert.ok(core.evidence.some((e) => e.stepId === step.stepId && e.kind === 'log'), `no log for ${step.stepId}`);
    }
    const summaries = core.events.filter((e) => e['kind'] === 'x-playwright.step').map((e) => String(e['summary']));
    assert.ok(summaries.some((s) => s.startsWith('first step')), summaries.join(' | '));
    assert.ok(summaries.some((s) => s.startsWith('inner step')), summaries.join(' | '));
  });

});

describe('a run that stops early', () => {
  test('accounts for every test that never started as an error that says so', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('outcomes', { TESTS_CORE_URL: core.url }, ['--max-failures=1', '--workers=1']);
      assert.notEqual(run.code, 0);
      assert.equal(core.steps.size, 7, 'every test of the project has a step');
      assert.equal(stepNamed(core, 'passes').result, 'pass');
      assert.equal(stepNamed(core, 'fails an assertion').result, 'fail');
      for (const part of ['is skipped', 'times out', 'is expected to fail and does', 'is expected to fail and passes', 'has a step']) {
        const step = stepNamed(core, part);
        assert.equal(step.result, 'error', part);
        assert.match(step.failure ?? '', /never ran/u, part);
      }
      assert.deepEqual(core.closed[0]?.['counts'], { total: 7, passed: 1, failed: 1, errored: 5, skipped: 0 });
    } finally {
      await core.close();
    }
  });
});

describe('an error outside any test', () => {
  test('a spec file that cannot load makes the run result error, and the run exits non-zero', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('importerror', { TESTS_CORE_URL: core.url });
      assert.notEqual(run.code, 0, `${run.stdout}${run.stderr}`);
      // Playwright stops the whole run when a file cannot load, so no test of the project ran.
      assert.deepEqual(core.closed[0]?.['counts'], { total: 1, passed: 0, failed: 0, errored: 1, skipped: 0 });
      const extra = stepNamed(core, 'errors outside any test');
      assert.equal(extra.result, 'error');
      assert.match(extra.failure ?? '', /tests-playwright-reporter-no-such-module/u);
      assert.equal(core.closed[0]?.['verdict'], 'error');
      assert.match(run.stdout, /verdict=error /u);
    } finally {
      await core.close();
    }
  });

  test('a global setup that throws makes the run result error', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('setuperror', { TESTS_CORE_URL: core.url });
      assert.notEqual(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.equal(core.closed[0]?.['verdict'], 'error', `${run.stdout}${run.stderr}`);
      assert.match(stepNamed(core, 'errors outside any test').failure ?? '', /global setup failed on purpose/u);
    } finally {
      await core.close();
    }
  });
});

describe('a test that the run interrupted', () => {
  test('is an error, never a skip', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('interrupt', { TESTS_CORE_URL: core.url });
      assert.notEqual(run.code, 0);
      assert.equal(stepNamed(core, 'fails while the other runs').result, 'fail');
      const interrupted = stepNamed(core, 'is still running when the run stops');
      assert.equal(interrupted.result, 'error', `${run.stdout}${run.stderr}`);
      assert.equal(core.closed[0]?.['verdict'], 'error');
    } finally {
      await core.close();
    }
  });
});

describe('a fixture or a hook that throws', () => {
  test('is an error for the test that needed it, and for the tests a failed beforeAll or serial group skipped', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('hooks', { TESTS_CORE_URL: core.url });
      assert.notEqual(run.code, 0);
      const failures: Array<[string, string, RegExp]> = [
        ['uses a broken fixture', 'error', /fixture or hook failed/u],
        ['has a failing beforeEach', 'error', /fixture or hook failed/u],
        ['first after a failed beforeAll', 'error', /fixture or hook failed/u],
        ['serial one fails', 'fail', /toBe/u],
        ['serial two is skipped by the group', 'error', /never ran|did not run/u],
      ];
      for (const [part, result, text] of failures) {
        const step = stepNamed(core, part);
        assert.equal(step.result, result, `${part}: ${step.failure ?? ''}`);
        assert.match(step.failure ?? '', text, part);
      }
      assert.equal(stepNamed(core, 'second after a failed beforeAll').result, 'error');
    } finally {
      await core.close();
    }
  });
});

describe('a credential the core does not accept', () => {
  const leg = { MOCKS_RUN_ID: 'run-fake0001' };

  test('a missing credential fails the run with exactly one line on standard error', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, ...leg });
      assert.notEqual(run.code, 0, `${run.stdout}${run.stderr}`);
      const lines = run.stderr.split('\n').filter((l) => l.startsWith('tests-playwright-reporter:'));
      assert.equal(lines.length, 1, run.stderr);
      assert.match(lines[0] ?? '', /credential-refused/u);
      assert.equal(core.steps.size, 0);
    } finally {
      await core.close();
    }
  });

  test('a refused credential fails the run with exactly one line, and the credential is not printed', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, ...leg, MOCKS_RUN_TOKEN: 'a-wrong-credential-value' });
      assert.notEqual(run.code, 0, `${run.stdout}${run.stderr}`);
      const lines = run.stderr.split('\n').filter((l) => l.startsWith('tests-playwright-reporter:'));
      assert.equal(lines.length, 1, run.stderr);
      assert.ok(!`${run.stdout}${run.stderr}`.includes('a-wrong-credential-value'));
    } finally {
      await core.close();
    }
  });

  test('an accepted credential attaches the run', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, ...leg, MOCKS_RUN_TOKEN: LEG_TOKEN });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.equal(core.closed[0]?.['verdict'], 'pass');
    } finally {
      await core.close();
    }
  });
});

describe('the project of the test run', () => {
  const leg = { MOCKS_RUN_ID: 'run-fake0001', MOCKS_RUN_TOKEN: LEG_TOKEN };

  async function projectsSent(fixture: string, env: Record<string, string>): Promise<unknown[]> {
    const core = await startFakeCore();
    try {
      const run = await runFixture(fixture, { TESTS_CORE_URL: core.url, ...env });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      return core.opened.map((o) => o.project);
    } finally {
      await core.close();
    }
  }

  test('TESTS_PROJECT names it on open and on attach, also over the project option', async () => {
    assert.deepEqual(await projectsSent('allpass', { TESTS_PROJECT: 'p1' }), ['p1']);
    assert.deepEqual(await projectsSent('named', { TESTS_PROJECT: 'p1' }), ['p1']);
    assert.deepEqual(await projectsSent('allpass', { TESTS_PROJECT: 'p1', ...leg }), ['p1']);
    assert.deepEqual(await projectsSent('named', { TESTS_PROJECT: 'p1', ...leg }), ['p1']);
  });

  test('an empty or unset TESTS_PROJECT leaves the option, then the directory', async () => {
    for (const env of [{ TESTS_PROJECT: '' }, {}]) {
      assert.deepEqual(await projectsSent('named', env), ['from-option']);
      assert.deepEqual(await projectsSent('allpass', env), ['allpass']);
      assert.deepEqual(await projectsSent('named', { ...env, ...leg }), ['from-option']);
    }
  });
});

describe('a recorded trace', () => {
  test('is stored as an artifact of its step', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('trace', { TESTS_CORE_URL: core.url });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      const step = stepNamed(core, 'records a trace');
      const traces = core.evidence.filter((e) => e.stepId === step.stepId && e.kind === 'artifact' && e.bytes.subarray(0, 2).toString('latin1') === 'PK');
      assert.equal(traces.length, 1, `evidence kinds: ${core.evidence.map((e) => e.kind).join(',')}`);
    } finally {
      await core.close();
    }
  });
});

describe('a retried test', () => {
  test('is one step with the final outcome, and the earlier attempts are events', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('flaky', { TESTS_CORE_URL: core.url });
      assert.notEqual(run.code, 0, 'the always-failing test must fail the run');
      assert.equal(core.steps.size, 2);
      assert.equal(stepNamed(core, 'fails once, then passes').result, 'pass');
      assert.equal(stepNamed(core, 'always fails').result, 'fail');
      const attempts = core.events.filter((e) => e['kind'] === 'x-playwright.attempt');
      assert.equal(attempts.length, 1 + 2, 'one earlier attempt of the flaky test and two of the failing one');
    } finally {
      await core.close();
    }
  });
});

describe('the worker side', () => {
  test('holds no credential, gets its own trace context and has its attachments stored', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('probe', { TESTS_CORE_URL: core.url, TESTS_RUN_TOKEN: 'a-credential-a-parent-handed-down', MOCKS_RUN_TOKEN: 'another-credential-value' });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      for (const step of core.steps.values()) assert.equal(step.result, 'pass', step.stepId);
      const kinds = core.evidence.map((e) => e.kind);
      assert.ok(kinds.includes('screenshot'), kinds.join(','));
      assert.ok(core.evidence.some((e) => e.kind === 'log' && e.bytes.toString('utf8') === 'a note that names no credential'));
      assert.ok(core.evidence.some((e) => e.kind === 'artifact' && e.bytes.toString('utf8') === '{"k":1}'));
    } finally {
      await core.close();
    }
  });
});

describe('a core that cannot be used', () => {
  test('the same project exits zero when the core is there (so the non-zero exits below are the reporter\'s)', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.equal(core.closed[0]?.['verdict'], 'pass');
    } finally {
      await core.close();
    }
  });

  test('an unreachable core fails the run with one plain line on standard error', async () => {
    const core = await startFakeCore();
    const url = core.url;
    await core.close();
    const run = await runFixture('allpass', { TESTS_CORE_URL: url });
    assert.notEqual(run.code, 0, 'the run must not pass when nothing could be reported');
    const lines = run.stderr.split('\n').filter((l) => l.startsWith('tests-playwright-reporter:'));
    assert.equal(lines.length, 1, run.stderr);
    assert.match(lines[0] ?? '', /GET \/v1\/spec could not be read/u);
  });

  test('no core address fails the run and names the variable', async () => {
    const run = await runFixture('allpass', {});
    assert.notEqual(run.code, 0);
    assert.match(run.stderr, /TESTS_CORE_URL is not set/u);
  });

  test('a core that serves no version this reporter speaks is refused by name', async () => {
    const core = await startFakeCore(['v2']);
    try {
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url });
      assert.notEqual(run.code, 0);
      assert.match(run.stderr, /serves spec versions \[v2\] and this reporter speaks v1/u);
      assert.equal(core.steps.size, 0, 'nothing may be started on a core that was refused');
    } finally {
      await core.close();
    }
  });
});

describe('where the mocks of a run listen', () => {
  const one = { 'sample-http': { protocol: 'http', url: 'http://127.0.0.1:41001' } };
  const two = { ...one, 'sample-smtp': { protocol: 'smtp', url: 'smtp://127.0.0.1:41002' } };
  const inherited = '{"sample-http":{"protocol":"http","url":"http://another-run.invalid"}}';
  const leg = { MOCKS_RUN_ID: 'run-fake0001', MOCKS_RUN_TOKEN: LEG_TOKEN };

  interface Seen {
    project: string;
    title: string;
    workerIndex: number;
    value: string | null;
  }

  type MocksRun = Run & { seen: Seen[] };

  /** Runs the fixture and returns the run with what each of its tests found in its environment. */
  async function runMocks(env: Record<string, string>): Promise<MocksRun> {
    const dir = mkdtempSync(path.join(tmpdir(), 'mocks-fixture-'));
    const out = path.join(dir, 'seen.jsonl');
    try {
      const run = await runFixture('mocks', { FIXTURE_OUT: out, ...env });
      const lines = existsSync(out) ? readFileSync(out, 'utf8').trim().split('\n') : [];
      return { ...run, seen: lines.map((l) => JSON.parse(l) as Seen) };
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  }

  async function against(open: OpenAnswer, env: Record<string, string>): Promise<MocksRun & { core: FakeCore }> {
    const core = await startFakeCore(['v1'], open);
    try {
      return { ...(await runMocks({ TESTS_CORE_URL: core.url, ...env })), core };
    } finally {
      await core.close();
    }
  }

  /** Every test of both projects ran, and each found the variable absent. */
  function assertAbsent(run: MocksRun): void {
    assert.deepEqual(run.seen.map((s) => s.value), [null, null, null, null], `${run.stdout}${run.stderr}`);
  }

  for (const endpoints of [one, two]) {
    const mocks = Object.keys(endpoints);
    test(`every test of a standalone run finds ${mocks.length} mock(s), also in a replacing worker`, async () => {
      const run = await against({ endpoints }, { FIXTURE_MOCKS: mocks.join(','), FIXTURE_FAIL: '1', TESTS_MOCK_ENDPOINTS: inherited });
      assert.equal(run.seen.length, 4, `${run.stdout}${run.stderr}`);
      for (const s of run.seen) assert.deepEqual(JSON.parse(s.value ?? 'null'), endpoints, `${s.project} ${s.title}`);
      assert.deepEqual([...new Set(run.seen.map((s) => s.project))].sort(), ['one', 'two']);
      assert.ok(new Set(run.seen.map((s) => s.workerIndex)).size > 2, 'a failed test must have replaced a worker');
      assert.deepEqual(run.core.opened.map((o) => o.mocks), [mocks], 'the run is opened exactly once');
    });
  }

  test('the value carries protocol and url and nothing else', async () => {
    const secret = 'mock-token-4f1c9a77';
    const endpoints = { 'sample-http': { ...one['sample-http'], token: secret, note: { key: secret } } };
    const run = await against({ endpoints }, { FIXTURE_MOCKS: 'sample-http' });
    assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
    assert.equal(run.seen.length, 4);
    for (const s of run.seen) {
      assert.ok(!(s.value ?? '').includes(secret), s.value ?? '');
      assert.deepEqual(JSON.parse(s.value ?? 'null'), one);
    }
  });

  test('an answer that names no mock leaves the variable absent', async () => {
    const run = await against({ endpoints: {} }, { FIXTURE_MOCKS: 'sample-http', TESTS_MOCK_ENDPOINTS: inherited });
    assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
    assertAbsent(run);
  });

  test('a run without mocks has no variable, not even an inherited one', async () => {
    const run = await against({ endpoints: one }, { TESTS_MOCK_ENDPOINTS: inherited });
    assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
    assertAbsent(run);
  });

  test('a leg has no variable, whatever its answer and its environment name', async () => {
    const run = await against({ endpoints: one }, { ...leg, FIXTURE_MOCKS: 'sample-http', TESTS_MOCK_ENDPOINTS: inherited });
    assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
    assertAbsent(run);
  });

  // Node 22.21, 24 and later read a proxy from the environment; the flag of the same switch says so.
  const noEnvProxy = process.allowedNodeEnvironmentFlags.has('--use-env-proxy') ? false : 'this Node has no NODE_USE_ENV_PROXY, so it cannot reach a core through a proxy';

  /**
   * Runs the fixture against a core that only a proxy can reach: its name never resolves. Returns
   * the run with the calls the proxy passed on to the core.
   */
  async function throughProxy(env: Record<string, string>): Promise<MocksRun & { core: FakeCore; passedOn: string[] }> {
    const core = await startFakeCore(['v1'], { endpoints: one });
    const corePort = Number(new URL(core.url).port);
    const passedOn: string[] = [];
    // A request arrives with an absolute address, or in a CONNECT tunnel with a path: both are served.
    const proxy = http.createServer((req, res) => {
      const { pathname, search } = new URL(req.url ?? '/', 'http://core.invalid');
      passedOn.push(`${req.method} ${pathname}`);
      const onward = http.request({ host: '127.0.0.1', port: corePort, method: req.method, path: `${pathname}${search}`, headers: req.headers }, (answer) => {
        res.writeHead(answer.statusCode ?? 502, answer.headers);
        answer.pipe(res);
      });
      onward.on('error', () => res.destroy());
      req.pipe(onward);
    });
    proxy.on('connect', (_req, socket) => {
      socket.write('HTTP/1.1 200 Connection Established\r\n\r\n');
      proxy.emit('connection', socket);
    });
    await new Promise<void>((resolve) => proxy.listen(0, '127.0.0.1', resolve));
    const address = `http://127.0.0.1:${(proxy.address() as AddressInfo).port}`;
    try {
      const run = await runMocks({ TESTS_CORE_URL: 'http://core.invalid', NODE_USE_ENV_PROXY: '1', HTTP_PROXY: address, ...env });
      return { ...run, core, passedOn };
    } finally {
      proxy.closeAllConnections();
      await new Promise<void>((resolve) => proxy.close(() => resolve()));
      await core.close();
    }
  }

  test('a run with mocks opens through the proxy of its environment, and its tests see the addresses', { skip: noEnvProxy }, async () => {
    const run = await throughProxy({ FIXTURE_MOCKS: 'sample-http' });
    assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
    assert.equal(run.seen.length, 4, `${run.stdout}${run.stderr}`);
    for (const s of run.seen) assert.deepEqual(JSON.parse(s.value ?? 'null'), one, `${s.project} ${s.title}`);
    assert.deepEqual(run.passedOn.slice(0, 2), ['GET /v1/spec', 'POST /v1/test-runs']);
    assert.deepEqual(run.core.opened.map((o) => o.mocks), [['sample-http']]);
  });

  test('a run without mocks opens through the proxy of its environment', { skip: noEnvProxy }, async () => {
    const run = await throughProxy({});
    assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
    assertAbsent(run);
    assert.deepEqual(run.passedOn.slice(0, 2), ['GET /v1/spec', 'POST /v1/test-runs']);
  });

  const reporterLines = (run: Run): string[] => run.stderr.split(/[\n\u2028]/u).filter((l) => l.startsWith('tests-playwright-reporter:'));

  const token = 'ttr_shaped-extra-value-456';
  const good = one['sample-http'];
  for (const [title, endpoints, named] of [
    ['an entry that is null', { a: null }, 'a'],
    ['an entry without url', { a: { protocol: 'http' } }, 'a'],
    ['an entry with an empty url', { a: { protocol: 'http', url: '' } }, 'a'],
    ['an entry without protocol', { a: { url: good.url } }, 'a'],
    ['an entry whose url is a number', { a: { protocol: 'http', url: 7 } }, 'a'],
    ['an entry that is a string', { a: good.url }, 'a'],
    ['an entry that is a list', { a: [good] }, 'a'],
    ['one good mock beside a bad one', { a: good, b: { protocol: 'grpc' } }, 'b'],
    ['a mock name that holds line breaks', { 'bad\nmock\u2028name': null }, 'bad\nmock\u2028name'],
    ['an entry that holds a token', { a: { protocol: 'http', token } }, 'a'],
    ['endpoints that is a string', 'no', '0'],
    ['endpoints that is a list', [good], '0'],
  ] as Array<[string, unknown, string]>) {
    test(`with mocks and ${title} the opening fails in one line and the tests run without the variable`, async () => {
      const run = await against({ endpoints: endpoints as Record<string, unknown> }, { FIXTURE_MOCKS: 'a', TESTS_MOCK_ENDPOINTS: inherited });
      assert.notEqual(run.code, 0, `${run.stdout}${run.stderr}`);
      assertAbsent(run);
      const lines = reporterLines(run);
      assert.equal(lines.length, 1, run.stderr);
      const quoted = JSON.stringify(named).replaceAll('\u2028', '\\u2028');
      assert.ok(lines[0]?.includes(`no usable address for the mock ${quoted}`), run.stderr);
      assert.ok(lines[0]?.includes('NEXT — '), run.stderr);
      for (const value of [token, good.url]) assert.ok(!`${run.stdout}${run.stderr}`.includes(value), run.stderr);
      assert.deepEqual(run.core.auth.map((a) => a.path), ['/v1/spec', '/v1/test-runs']);
    });
  }

  test('a leg whose answer holds a null entry goes on', async () => {
    const run = await against({ endpoints: { a: null } }, { ...leg, FIXTURE_MOCKS: 'a' });
    assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
    assertAbsent(run);
    assert.equal(run.core.closed.length, 1);
  });

  /** The same failure through the queue (no mocks) and before the first worker (mocks): one line, one exit code. */
  async function assertSameFailure(url: string, line: RegExp): Promise<void> {
    const queued = await runMocks({ TESTS_CORE_URL: url });
    const early = await runMocks({ TESTS_CORE_URL: url, FIXTURE_MOCKS: 'sample-http', TESTS_MOCK_ENDPOINTS: inherited });
    assert.equal(reporterLines(early).length, 1, early.stderr);
    assert.match(reporterLines(early)[0] ?? '', line);
    assert.deepEqual(reporterLines(early), reporterLines(queued));
    assert.notEqual(early.code, 0);
    assert.equal(early.code, queued.code);
    assertAbsent(early);
  }

  test('a refused open prints the same one line as without mocks', async () => {
    const core = await startFakeCore(['v1'], { refuse: 'run-open-not-allowed' });
    try {
      await assertSameFailure(core.url, /refused \[run-open-not-allowed\]: the open is refused$/u);
      assert.equal(core.opened.length, 2, 'one open for each of the two runs');
    } finally {
      await core.close();
    }
  });

  test('a core nobody listens for prints one line, and the tests still run', async () => {
    const core = await startFakeCore();
    await core.close();
    await assertSameFailure(core.url, /GET \/v1\/spec could not be read/u);
  });

  test('a core of another version is refused by the same line', async () => {
    const core = await startFakeCore(['v2']);
    try {
      await assertSameFailure(core.url, /serves spec versions \[v2\] and this reporter speaks v1/u);
      assert.equal(core.opened.length, 0, 'nothing is opened on a core that was refused');
    } finally {
      await core.close();
    }
  });
});
