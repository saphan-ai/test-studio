// The reporter, run by `node --test` itself over small projects against an in-process core.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { after, before, describe, test } from 'node:test';
import { LEG_TOKEN, startFakeCore, type FakeCore, type RecordedStep } from './fakecore.ts';

const packageDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const reporterModule = path.join(packageDir, 'src', 'index.ts');
/** Longest a run of a fixture may take. */
const RUN_LIMIT_MS = 60_000;

interface Run {
  code: number | null;
  stdout: string;
  stderr: string;
}

/** Runs the test files of one fixture with exactly the given environment (plus the host's PATH, HOME and TMPDIR). */
function runFixture(fixture: string, env: Record<string, string>, extraArgs: string[] = []): Promise<Run> {
  // The test runner that runs this file marks its child processes; a fixture's own run must not inherit that.
  const hostEnv: Record<string, string> = {};
  for (const k of ['PATH', 'HOME', 'TMPDIR']) {
    const v = process.env[k];
    if (v !== undefined) hostEnv[k] = v;
  }
  const args = ['--test', ...(extraArgs.length > 0 ? extraArgs : [`--test-reporter=${reporterModule}`, '--test-reporter-destination=stdout']), `test/fixtures/${fixture}/`];
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, args, { cwd: packageDir, env: { ...hostEnv, ...env }, stdio: ['ignore', 'pipe', 'pipe'] });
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
  const found = [...core.steps.values()].find((s) => s.stepId.endsWith(` > ${part}`) || s.stepId === part);
  assert.ok(found, `no step whose id ends with "${part}" among ${[...core.steps.keys()].join(' | ')}`);
  return found;
}

function scratch(): string {
  return mkdtempSync(path.join(tmpdir(), 'tests-node-test-'));
}

describe('a run against a core', () => {
  let core: FakeCore;
  let dir: string;
  before(async () => {
    core = await startFakeCore();
    dir = scratch();
  });
  after(async () => {
    await core.close();
    rmSync(dir, { recursive: true, force: true });
  });

  test('every outcome is reported as the result it is, and the result file says fail', async () => {
    const resultFile = path.join(dir, 'outcomes.json');
    const run = await runFixture('outcomes', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
    assert.notEqual(run.code, 0, `node --test must exit non-zero when a test failed:\n${run.stdout}${run.stderr}`);
    const expected: Array<[string, string]> = [
      ['passes', 'pass'],
      ['fails an assertion', 'fail'],
      ['is skipped', 'skip'],
      ['is todo and passes', 'pass'],
      ['is todo and fails', 'skip'],
      ['suite > inner passes', 'pass'],
      ['suite > deeper > leaf', 'pass'],
      ['suite > deeper > leaf > subtest', 'pass'],
    ];
    assert.equal(core.steps.size, expected.length, [...core.steps.keys()].join(' | '));
    for (const [part, result] of expected) assert.equal(stepNamed(core, part).result, result, `step "${part}"`);
    assert.match(stepNamed(core, 'fails an assertion').failure ?? '', /Expected values to be strictly equal/u);
    assert.equal(core.closed.length, 1);
    assert.deepEqual(core.closed[0]?.['counts'], { total: 8, passed: 5, failed: 1, errored: 0, skipped: 2 });
    assert.equal(core.closed[0]?.['verdict'], 'fail');
    const written = JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string };
    assert.equal(written.verdict, 'fail');
    assert.match(run.stdout, /^- evidence: test-studio-run run-fake0001\/tr-fake0001 verdict=fail /mu);
  });

  test('a failing test is never published as a pass', () => {
    for (const s of core.steps.values()) {
      if (s.stepId.endsWith('fails an assertion')) assert.notEqual(s.result, 'pass');
    }
  });

  test('every step has a log as evidence, and the four required events were emitted', () => {
    const logged = new Set(core.evidence.filter((e) => e.kind === 'log').map((e) => e.stepId));
    for (const id of core.steps.keys()) assert.ok(logged.has(id), `no log for step ${id}`);
    const kinds = new Set(core.events.map((e) => e['kind']));
    for (const k of ['run.opened', 'step.started', 'step.finished', 'run.closed', 'evidence.stored']) assert.ok(kinds.has(k), `no ${k} event`);
    const lastCalls = core.calls.slice(-2);
    assert.deepEqual(lastCalls, ['POST /v1/test-runs/tr-fake0001/events', 'POST /v1/test-runs/tr-fake0001/close'], 'run.closed comes before the close');
  });
});

describe('outcomes that are errors', () => {
  test('a failed hook and a timeout are errors, and the result file says error', async () => {
    const core = await startFakeCore();
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('errors', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
      assert.notEqual(run.code, 0);
      assert.equal(stepNamed(core, 'hooks > needs the database').result, 'error');
      assert.match(stepNamed(core, 'hooks > needs the database').failure ?? '', /hook/u);
      assert.equal(stepNamed(core, 'times out').result, 'error');
      assert.match(stepNamed(core, 'times out').failure ?? '', /timed out/u);
      assert.equal(stepNamed(core, 'passes').result, 'pass');
      assert.equal((JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string }).verdict, 'error');
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('a failing subtest fails its parent too, and a suite whose setup fails leaves no pass', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('subtests', { TESTS_CORE_URL: core.url });
      assert.notEqual(run.code, 0);
      assert.equal(stepNamed(core, 'parent > child fails').result, 'fail');
      assert.equal(stepNamed(core, 'parent').result, 'fail');
      assert.match(stepNamed(core, 'parent').failure ?? '', /subtest/u);
      assert.equal(stepNamed(core, 'group > never runs').result, 'error');
      assert.equal(core.closed[0]?.['verdict'], 'error');
      assert.ok([...core.steps.values()].every((s) => s.result !== 'pass'), [...core.steps.values()].map((s) => `${s.stepId}=${s.result}`).join(' | '));
    } finally {
      await core.close();
    }
  });

  test('a file that fails to load is one error step, and never a pass', async () => {
    const core = await startFakeCore();
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('loaderror', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
      assert.notEqual(run.code, 0);
      assert.equal(stepNamed(core, 'the other file passes').result, 'pass');
      const broken = [...core.steps.values()].filter((s) => s.stepId.includes('broken.test.ts'));
      assert.equal(broken.length, 1, [...core.steps.keys()].join(' | '));
      assert.equal(broken[0]?.result, 'error');
      assert.ok((broken[0]?.failure ?? '') !== '');
      assert.deepEqual(core.closed[0]?.['counts'], { total: 2, passed: 1, failed: 0, errored: 1, skipped: 0 });
      assert.equal((JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string }).verdict, 'error');
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe('a step whose start is lost', () => {
  for (const fault of ['refuse', 'drop'] as const) {
    test(`a failing test whose start the core ${fault === 'refuse' ? 'refuses' : 'never answers'} is an error step, and the run is never a pass`, async () => {
      const core = await startFakeCore(['v1'], { startFault: (id) => (id.endsWith('fails and its start is lost') ? fault : undefined) });
      const dir = scratch();
      try {
        const resultFile = path.join(dir, 'result.json');
        const run = await runFixture('lost', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
        assert.notEqual(run.code, 0);
        const lost = [...core.steps.values()].find((s) => s.stepId.includes('fails and its start is lost'));
        assert.ok(lost, `no step for the lost test among ${[...core.steps.keys()].join(' | ')}`);
        assert.equal(lost.result, 'error');
        assert.match(lost.failure ?? '', /start/u);
        assert.equal(stepNamed(core, 'passes').result, 'pass');
        const written = JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string };
        assert.notEqual(written.verdict, 'pass');
        assert.doesNotMatch(run.stdout, /verdict=pass/u);
      } finally {
        await core.close();
        rmSync(dir, { recursive: true, force: true });
      }
    });
  }

  test('a start the core accepted but the reporter never heard of leaves the lost test an error, never a pass', async () => {
    const core = await startFakeCore(['v1'], { startFault: (id) => (id.endsWith('fails and its start is lost') ? 'accept-then-drop' : undefined) });
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('lost', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
      assert.notEqual(run.code, 0);
      const lost = [...core.steps.values()].filter((s) => s.stepId.includes('fails and its start is lost'));
      assert.equal(lost.length, 2, [...core.steps.keys()].join(' | '));
      assert.ok(lost.every((s) => s.result !== 'pass'), lost.map((s) => `${s.stepId}=${s.result}`).join(' | '));
      assert.equal(lost.find((s) => s.stepId.includes('[start lost]'))?.result, 'error');
      assert.equal((JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string }).verdict, 'error');
      assert.doesNotMatch(run.stdout, /verdict=pass/u);
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('a step result the core refuses is never published as a pass, even when the core counts pass', async () => {
    const core = await startFakeCore(['v1'], { resultFault: (id) => (id.endsWith('first') ? 'refuse' : undefined) });
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
      assert.notEqual(run.code, 0);
      assert.equal(stepNamed(core, 'first').result, undefined);
      assert.equal(stepNamed(core, 'second').result, 'pass');
      assert.equal(core.closed[0]?.['verdict'], 'pass', 'the core, counting only what it accepted, says pass');
      const written = JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string };
      assert.equal(written.verdict, 'error');
      assert.doesNotMatch(run.stdout, /verdict=pass/u);
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('when no step of the run can be started the core says pass, and the reporter writes the error document instead', async () => {
    const core = await startFakeCore(['v1'], { startFault: () => 'refuse' });
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('lost', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
      assert.notEqual(run.code, 0);
      assert.equal(core.steps.size, 0);
      const written = JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string; schema: string };
      assert.equal(written.verdict, 'error');
      assert.equal(written.schema, 'tests.run-error/v1');
      assert.doesNotMatch(run.stdout, /verdict=pass/u);
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe('the key of a test', () => {
  test('two tests with one title in two suites of one file are two steps', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('samename', { TESTS_CORE_URL: core.url });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.equal(stepNamed(core, 'A > x').result, 'pass');
      assert.equal(stepNamed(core, 'B > x').result, 'pass');
      assert.equal(core.steps.size, 2);
    } finally {
      await core.close();
    }
  });

  test('events without a test id are refused by name and the run is never a pass', async () => {
    const core = await startFakeCore();
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('samename', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile }, [
        `--test-reporter=${path.join(packageDir, 'test', 'helpers', 'no-testid-reporter.ts')}`, '--test-reporter-destination=stdout',
      ]);
      assert.notEqual(run.code, 0);
      assert.match(run.stderr, /testId/u);
      assert.equal(core.steps.size, 0, 'a test that cannot be told apart is not reported under a title');
      assert.equal((JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string }).verdict, 'error');
      assert.doesNotMatch(run.stdout, /verdict=pass/u);
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe('the result file and the environment', () => {
  test('all tests pass: the verdict is pass, and the singular names win over the plural ones', async () => {
    const core = await startFakeCore();
    const other = await startFakeCore();
    const dir = scratch();
    try {
      const singular = path.join(dir, 'singular.json');
      const plural = path.join(dir, 'plural.json');
      const run = await runFixture('allpass', {
        TEST_CORE_URL: core.url, TESTS_CORE_URL: other.url, TEST_RESULT_FILE: singular, TESTS_RESULT_FILE: plural,
      });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.equal(core.steps.size, 2);
      assert.equal(other.steps.size, 0, 'the plural core must not be used when the singular name is set');
      assert.equal((JSON.parse(readFileSync(singular, 'utf8')) as { verdict: string }).verdict, 'pass');
      assert.throws(() => readFileSync(plural, 'utf8'), /ENOENT/u);
    } finally {
      await core.close();
      await other.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('the plural names alone work', async () => {
    const core = await startFakeCore();
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'plural.json');
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.equal((JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string }).verdict, 'pass');
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('no core address: the run exits non-zero, says why, and the result file says error', async () => {
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('allpass', { TESTS_RESULT_FILE: resultFile });
      assert.notEqual(run.code, 0, 'a run that cannot be reported must not exit 0');
      assert.match(run.stderr, /TEST_CORE_URL is not set/u);
      const written = JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string };
      assert.equal(written.verdict, 'error');
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('a core that serves no version the reporter speaks is refused by name, and the result file says error', async () => {
    const core = await startFakeCore(['v2']);
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, TESTS_RESULT_FILE: resultFile });
      assert.notEqual(run.code, 0);
      assert.match(run.stderr, /serves spec versions \[v2\] and this reporter speaks v1/u);
      assert.equal(core.steps.size, 0);
      assert.equal((JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string }).verdict, 'error');
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('an unreachable core: the result file says error, never pass', async () => {
    const dir = scratch();
    try {
      const resultFile = path.join(dir, 'result.json');
      const run = await runFixture('allpass', { TESTS_CORE_URL: 'http://127.0.0.1:1', TESTS_RESULT_FILE: resultFile });
      assert.notEqual(run.code, 0);
      assert.equal((JSON.parse(readFileSync(resultFile, 'utf8')) as { verdict: string }).verdict, 'error');
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe('the project of the run', () => {
  test('TESTS_PROJECT is the project on an open, and an unset or empty one leaves the default', async () => {
    for (const [env, expected] of [
      [{ TESTS_PROJECT: 'p1' }, 'p1'],
      [{ TESTS_PROJECT: '' }, 'tests-node-test-reporter'],
      [{}, 'tests-node-test-reporter'],
    ] as Array<[Record<string, string>, string]>) {
      const core = await startFakeCore();
      try {
        const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, ...env });
        assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
        assert.deepEqual(core.projects, [expected], JSON.stringify(env));
      } finally {
        await core.close();
      }
    }
  });

  test('TESTS_PROJECT is the project on an attach inside a leg', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, MOCKS_RUN_ID: 'run-fake0001', MOCKS_RUN_TOKEN: LEG_TOKEN, TESTS_PROJECT: 'p1' });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.ok(core.calls.includes('POST /v1/runs/run-fake0001/test-runs'));
      assert.deepEqual(core.projects, ['p1']);
    } finally {
      await core.close();
    }
  });
});

describe('a leg and the credentials', () => {
  test('inside a leg it attaches, never opens, and no credential reaches a test or any printed line', async () => {
    const core = await startFakeCore();
    const dir = scratch();
    try {
      const probeOut = path.join(dir, 'probe.json');
      const run = await runFixture('probe', {
        TESTS_CORE_URL: core.url, MOCKS_RUN_ID: 'run-fake0001', MOCKS_RUN_TOKEN: LEG_TOKEN, TESTS_RUN_TOKEN: 'handed-down-token', PROBE_OUT: probeOut,
      });
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.ok(!core.calls.includes('POST /v1/test-runs'), 'it must attach, not open');
      assert.ok(core.calls.includes('POST /v1/runs/run-fake0001/test-runs'));
      const seen = JSON.parse(readFileSync(probeOut, 'utf8')) as { headers: Record<string, string>; names: string[]; values: string };
      assert.deepEqual(seen.names, [], 'a test must not see a credential variable');
      for (const secret of [LEG_TOKEN, 'handed-down-token', core.credential]) {
        assert.ok(!seen.values.includes(secret), 'a credential reached the test environment');
        assert.ok(!`${run.stdout}${run.stderr}`.includes(secret), 'a credential was printed');
      }
      const step = [...core.steps.values()][0];
      assert.ok(step !== undefined);
      assert.equal(seen.headers['traceparent'], step.traceparent, 'the test must get the step traceparent');
      assert.match(seen.headers['baggage'] ?? '', /mocks\.step=/u);
    } finally {
      await core.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('a refused attach prints one line naming the refusal and is not sent again', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url, MOCKS_RUN_ID: 'run-fake0001', MOCKS_RUN_TOKEN: 'wrong-token-value' });
      assert.notEqual(run.code, 0);
      assert.match(run.stderr, /refused \[credential-refused\]/u);
      assert.equal(core.calls.filter((c) => c.startsWith('POST /v1/runs/')).length, 1, 'a refusal is a decision and is never retried');
    } finally {
      await core.close();
    }
  });
});

describe('a project that already uses --import', () => {
  test('the reporter is one more flag beside it', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('imports', { TESTS_CORE_URL: core.url }, [
        `--import=${path.join(packageDir, 'test', 'fixtures', 'imports', 'preload.mjs')}`,
        `--test-reporter=${reporterModule}`, '--test-reporter-destination=stdout',
      ]);
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.equal(stepNamed(core, 'sees what --import loaded').result, 'pass');
    } finally {
      await core.close();
    }
  });
});

describe('beside Node\'s own reporter', () => {
  test('the spec reporter keeps printing to the terminal while this one reports', async () => {
    const core = await startFakeCore();
    try {
      const run = await runFixture('allpass', { TESTS_CORE_URL: core.url }, [
        '--test-reporter=spec', '--test-reporter-destination=stdout',
        `--test-reporter=${reporterModule}`, '--test-reporter-destination=stderr',
      ]);
      assert.equal(run.code, 0, `${run.stdout}${run.stderr}`);
      assert.match(run.stdout, /✔ first/u);
      assert.match(run.stdout, /^- evidence: test-studio-run /mu);
      assert.equal(core.steps.size, 2);
    } finally {
      await core.close();
    }
  });
});
