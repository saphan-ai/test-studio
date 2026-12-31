// Writes the mock addresses this file's process found when it was loaded, to the directory MOCKS_OUT.
import { writeFileSync } from 'node:fs';
import path from 'node:path';
import { test } from 'node:test';
import { traceHeaders } from '../../../src/tracectx.ts';

const value = process.env['TESTS_MOCK_ENDPOINTS'] ?? null;

test('writes what the first file found', async (t) => {
  // A step is started only in an open run: with one file at a time, the next file starts after the open.
  if (process.env['MOCKS_AWAIT_OPEN'] !== undefined) await traceHeaders(t, { file: import.meta.filename });
  writeFileSync(path.join(process.env['MOCKS_OUT'] ?? '', 'first.json'), JSON.stringify({ value }));
});
