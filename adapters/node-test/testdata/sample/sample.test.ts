// The sample project the conformance suite runs the reporter over: four items (a passing, a
// failing and a skipped test, and one whose hook fails before its body runs).
import assert from 'node:assert/strict';
import { beforeEach, describe, test } from 'node:test';
import { traceHeaders } from '../../dist/tracectx.js';

const sutURL = process.env['TESTS_CONFORMANCE_SUT_URL'] ?? '';

test('passes', async (t) => {
  const response = await fetch(`${sutURL}/sut/ping`, { headers: await traceHeaders(t, { file: import.meta.filename }) });
  assert.equal(response.ok, true);
});

test('fails', async (t) => {
  await fetch(`${sutURL}/sut/ping`, { headers: await traceHeaders(t, { file: import.meta.filename }) });
  assert.equal(4, 3);
});

test('is skipped', { skip: 'a skipped test never runs' }, () => {
  throw new Error('a skipped test never runs');
});

describe('hook fails', () => {
  beforeEach(() => {
    throw new Error('hook setup failed (database unreachable): the test body never ran');
  });
  test('body never runs', () => {
    assert.fail('the body must not run');
  });
});
