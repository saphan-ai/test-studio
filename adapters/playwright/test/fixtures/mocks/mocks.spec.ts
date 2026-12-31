import { appendFileSync } from 'node:fs';
import { test } from '@playwright/test';

// Read when the file is loaded, which is as early as a test can look.
const value = process.env['TESTS_MOCK_ENDPOINTS'] ?? null;
const out = process.env['FIXTURE_OUT'] ?? '';

function record(title: string): void {
  const { project, workerIndex } = test.info();
  appendFileSync(out, `${JSON.stringify({ project: project.name, title, workerIndex, value })}\n`);
}

test('first', () => {
  record('first');
  if (process.env['FIXTURE_FAIL'] !== undefined) throw new Error('failed on purpose, so that a new worker replaces this one');
});

test('second', () => record('second'));
