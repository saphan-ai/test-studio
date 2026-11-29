import { beforeEach, describe, test } from 'node:test';

describe('hooks', () => {
  beforeEach(() => {
    throw new Error('database unreachable: the test body never ran');
  });
  test('needs the database', () => {});
});

test('times out', { timeout: 100 }, async () => {
  await new Promise((resolve) => setTimeout(resolve, 2000));
});

test('passes', () => {});
