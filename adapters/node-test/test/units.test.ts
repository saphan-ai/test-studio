// The parts of the reporter that need no process of their own: the outcome mapping, the client's
// retry bound, the evidence helpers, the verdict and the helper for test authors.
import assert from 'node:assert/strict';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { describe, test } from 'node:test';
import { CoreClient, RETRY } from '../src/client.ts';
import { buildLog, sha256, truncateBytes } from '../src/evidence.ts';
import { displayName, mapOutcome, stripAnsi, uniqueStepId, type TestEventData } from '../src/outcome.ts';
import { stepKey, stepTrace, ENV_STEP_DIR } from '../src/tracectx.ts';
import { addResult, emptyCounts, verdictOf } from '../src/wire.ts';

function data(over: Partial<TestEventData> & { error?: Record<string, unknown> }): TestEventData {
  const { error, ...rest } = over;
  return { name: 't', nesting: 0, file: '/p/a.test.ts', details: { duration_ms: 1.4, type: 'test', ...(error === undefined ? {} : { error }) }, ...rest } as TestEventData;
}

describe('the outcome of a test', () => {
  test('a passed test is a pass', () => {
    assert.deepEqual(mapOutcome('pass', data({})), { result: 'pass', failure: '' });
  });

  test('a skipped test is a skip, with or without a reason', () => {
    assert.equal(mapOutcome('pass', data({ skip: 'later' })).result, 'skip');
    assert.equal(mapOutcome('pass', data({ skip: true })).result, 'skip');
  });

  test('a todo test that passes is a pass; one that fails does not fail the run, so it is a skip', () => {
    assert.equal(mapOutcome('pass', data({ todo: true })).result, 'pass');
    const failed = mapOutcome('fail', data({ todo: 'x', error: { failureType: 'testCodeFailure', cause: new Error('boom') } }));
    assert.equal(failed.result, 'skip');
    assert.equal(failed.failure, '');
  });

  test('a failed assertion is a fail with the error text', () => {
    const mapped = mapOutcome('fail', data({ error: { failureType: 'testCodeFailure', cause: Object.assign(new Error('Expected 1 to equal 2'), { code: 'ERR_ASSERTION' }) } }));
    assert.equal(mapped.result, 'fail');
    assert.match(mapped.failure, /Expected 1 to equal 2/u);
  });

  test('a thrown string or an error without a message still leaves text', () => {
    assert.match(mapOutcome('fail', data({ error: { failureType: 'testCodeFailure', cause: 'plain text' } })).failure, /plain text/u);
    assert.notEqual(mapOutcome('fail', data({ error: { failureType: 'testCodeFailure', cause: {} } })).failure, '');
    assert.notEqual(mapOutcome('fail', data({})).failure, '');
  });

  test('a timeout, a failed hook and a cancelled test are errors that name why', () => {
    const timeout = mapOutcome('fail', data({ error: { failureType: 'testTimeoutFailure', cause: 'test timed out after 100ms' } }));
    assert.equal(timeout.result, 'error');
    assert.match(timeout.failure, /timed out/u);
    const hook = mapOutcome('fail', data({ error: { failureType: 'hookFailed', cause: new Error('db down') } }));
    assert.equal(hook.result, 'error');
    assert.match(hook.failure, /hook/u);
    assert.match(hook.failure, /db down/u);
    const cancelled = mapOutcome('fail', data({ error: { failureType: 'cancelledByParent', cause: 'Promise resolution is still pending' } }));
    assert.equal(cancelled.result, 'error');
    assert.match(cancelled.failure, /cancelled|never finished/u);
  });

  test('a test that failed only because a subtest failed is a fail naming the subtests', () => {
    const mapped = mapOutcome('fail', data({ error: { failureType: 'subtestsFailed', cause: '1 subtest failed' } }));
    assert.equal(mapped.result, 'fail');
    assert.match(mapped.failure, /subtest/u);
  });

  test('terminal colour codes are removed from a stored failure', () => {
    assert.equal(stripAnsi('\u001b[31mred\u001b[39m'), 'red');
    const mapped = mapOutcome('fail', data({ error: { failureType: 'testCodeFailure', cause: new Error('\u001b[31mred\u001b[39m') } }));
    assert.ok(!mapped.failure.includes('\u001b'));
  });
});

describe('step names', () => {
  test('a name is the file relative to the working directory and the titles, joined with " > "', () => {
    assert.equal(displayName('/work/test/a.test.ts', ['suite', 'case'], '/work'), 'test/a.test.ts > suite > case');
  });

  test('an id is printable ASCII of at most 128 characters, and a duplicate gets a counter', () => {
    const used = new Set<string>();
    assert.equal(uniqueStepId('a > b', used), 'a > b');
    assert.equal(uniqueStepId('a > b', used), 'a > b~2');
    assert.equal(uniqueStepId('a > b', used), 'a > b~3');
    const odd = uniqueStepId('café ✔ ' + 'x'.repeat(200), used);
    assert.match(odd, /^[\x20-\x7E]{1,128}$/u);
    assert.ok(!used.has('café'));
  });
});

describe('the verdict', () => {
  test('error outranks fail, and a skip never fails a run', () => {
    const counts = emptyCounts();
    addResult(counts, 'skip');
    assert.equal(verdictOf(counts), 'pass');
    addResult(counts, 'fail');
    assert.equal(verdictOf(counts), 'fail');
    addResult(counts, 'error');
    assert.equal(verdictOf(counts), 'error');
    assert.deepEqual(counts, { total: 3, passed: 0, failed: 1, errored: 1, skipped: 1 });
  });
});

describe('the client', () => {
  const quiet = { redact: (s: string) => s, say: () => undefined };

  test('a 5xx answer is retried within the bound and then returned', async () => {
    let calls = 0;
    const client = new CoreClient(quiet, (async () => {
      calls++;
      return new Response('{}', { status: 503 });
    }) as typeof fetch);
    const answer = await client.send({ method: 'GET', url: 'http://core.invalid/v1/spec' });
    assert.equal(answer.status, 503);
    assert.equal(calls, RETRY.attempts);
  });

  test('a 4xx refusal is printed once and never sent again', async () => {
    let calls = 0;
    const said: string[] = [];
    const client = new CoreClient({ redact: (s) => s, say: (l) => said.push(l) }, (async () => {
      calls++;
      return new Response(JSON.stringify({ reason_code: 'step-unknown', message: 'no such step' }), { status: 422 });
    }) as typeof fetch);
    const answer = await client.send({ method: 'POST', url: 'http://core.invalid/x' });
    assert.equal(answer.status, 422);
    assert.equal(calls, 1);
    assert.deepEqual(said, ['refused [step-unknown]: no such step']);
  });

  test('a transport failure is retried and its text has credentials removed', async () => {
    let calls = 0;
    const client = new CoreClient({ redact: (s) => s.replaceAll('sekret', '[redacted]'), say: () => undefined }, (async () => {
      calls++;
      throw new Error('connect failed for sekret');
    }) as typeof fetch);
    const answer = await client.send({ method: 'GET', url: 'http://core.invalid/' });
    assert.equal(answer.status, 0);
    assert.equal(calls, RETRY.attempts);
    assert.equal(answer.error, 'connect failed for [redacted]');
  });
});

describe('evidence', () => {
  test('a log is redacted, carries the digest of its own bytes, and is cut at the limit', () => {
    const log = buildLog(['result: fail', 'token sekret leaked'], (s) => s.replaceAll('sekret', '[redacted]'), 1 << 20);
    assert.equal(log.kind, 'log');
    assert.ok(!log.bytes.toString('utf8').includes('sekret'));
    assert.equal(log.digest, sha256(log.bytes));
    const cut = truncateBytes('x'.repeat(100), 40);
    assert.ok(Buffer.byteLength(cut) <= 40);
    assert.match(cut, /truncated/u);
  });
});

describe('the helper for test authors', () => {
  test('a key depends on the file and the full name', () => {
    assert.equal(stepKey('/a.test.ts', 'x > y'), stepKey('/a.test.ts', 'x > y'));
    assert.notEqual(stepKey('/a.test.ts', 'x > y'), stepKey('/b.test.ts', 'x > y'));
    assert.notEqual(stepKey('/a.test.ts', 'x > y'), stepKey('/a.test.ts', 'x > z'));
  });

  test('outside a run under the reporter there is no trace context, and nothing waits', async () => {
    const saved = process.env[ENV_STEP_DIR];
    Reflect.deleteProperty(process.env, ENV_STEP_DIR);
    try {
      assert.equal(await stepTrace({ fullName: 'x' }, { file: '/a.test.ts', timeoutMs: 50 }), undefined);
    } finally {
      if (saved !== undefined) process.env[ENV_STEP_DIR] = saved;
    }
  });

  test('it reads the file the reporter wrote for its test, and fails by name when none comes', async () => {
    const dir = mkdtempSync(path.join(tmpdir(), 'tests-node-test-units-'));
    const saved = process.env[ENV_STEP_DIR];
    process.env[ENV_STEP_DIR] = dir;
    try {
      writeFileSync(path.join(dir, `${stepKey('/a.test.ts', 'x')}.json`), JSON.stringify({ traceparent: '00-aa-bb-01', baggage: 'k=v' }));
      assert.deepEqual(await stepTrace({ fullName: 'x' }, { file: '/a.test.ts', timeoutMs: 1000 }), { traceparent: '00-aa-bb-01', baggage: 'k=v' });
      await assert.rejects(stepTrace({ fullName: 'never' }, { file: '/a.test.ts', timeoutMs: 100 }), /no trace context/u);
    } finally {
      if (saved === undefined) Reflect.deleteProperty(process.env, ENV_STEP_DIR);
      else process.env[ENV_STEP_DIR] = saved;
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
