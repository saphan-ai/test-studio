import assert from 'node:assert/strict';
import { test } from 'node:test';

test('first', () => {
  assert.equal(1, 1);
});

test('second', () => {
  assert.ok(true);
});
