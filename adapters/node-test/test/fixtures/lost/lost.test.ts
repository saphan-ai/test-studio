import assert from 'node:assert/strict';
import { test } from 'node:test';

test('passes', () => {});

test('fails and its start is lost', () => {
  assert.equal(1, 2);
});
