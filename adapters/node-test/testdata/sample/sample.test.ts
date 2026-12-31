// The sample project the conformance suite runs the reporter over: five items (a passing, a
// failing and a skipped test, one whose hook fails before its body runs, and one that calls its
// mock, skipped when the run has none).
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

test('calls its mock', async (t) => {
  const value = process.env['TESTS_MOCK_ENDPOINTS'];
  if (value === undefined) {
    t.skip('TESTS_MOCK_ENDPOINTS is absent: this run has no mock of its own');
    return;
  }
  const mocks = JSON.parse(value) as Record<string, { protocol: string; url: string }>;
  const response = await fetch(mocks['sample-http']?.url ?? '', { method: 'POST', headers: await traceHeaders(t, { file: import.meta.filename }), body: value });
  assert.equal(response.ok, true);
});
