// Writes the mock addresses this file's process found when it was loaded, to the directory MOCKS_OUT.
import { writeFileSync } from 'node:fs';
import path from 'node:path';
import { test } from 'node:test';

const value = process.env['TESTS_MOCK_ENDPOINTS'] ?? null;

test('writes what the second file found', () => {
  writeFileSync(path.join(process.env['MOCKS_OUT'] ?? '', 'second.json'), JSON.stringify({ value }));
});
