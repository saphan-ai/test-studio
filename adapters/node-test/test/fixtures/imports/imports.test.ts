import assert from 'node:assert/strict';
import { test } from 'node:test';

test('sees what --import loaded', () => {
  assert.equal((globalThis as { preloaded?: boolean }).preloaded, true);
});
