import { before, describe, it, test } from 'node:test';

test('parent', async (t) => {
  await t.test('child fails', () => {
    throw new Error('child broke');
  });
});

describe('group', () => {
  before(() => {
    throw new Error('suite setup broke');
  });
  it('never runs', () => {});
});
