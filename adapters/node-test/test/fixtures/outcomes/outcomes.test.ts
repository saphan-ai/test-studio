import assert from 'node:assert/strict';
import { describe, it, test } from 'node:test';

test('passes', () => {});

test('fails an assertion', () => {
  assert.equal(1 + 1, 3);
});

test('is skipped', { skip: 'not today' }, () => {
  throw new Error('a skipped test never runs');
});

test('is todo and passes', { todo: 'later' }, () => {});

test('is todo and fails', { todo: true }, () => {
  throw new Error('still to do');
});

describe('suite', () => {
  it('inner passes', () => {});
  describe('deeper', () => {
    it('leaf', async (t) => {
      await t.test('subtest', () => {});
    });
  });
});
