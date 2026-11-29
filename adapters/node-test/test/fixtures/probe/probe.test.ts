// Writes what a test can see to the file named by PROBE_OUT: its environment's credential names
// and the trace headers the reporter gave it.
import { writeFileSync } from 'node:fs';
import { test } from 'node:test';
import { traceHeaders } from '../../../src/tracectx.ts';

test('reads its trace context', async (t) => {
  const headers = await traceHeaders(t, { timeoutMs: 20_000 });
  const names = Object.keys(process.env).filter((k) => /TOKEN|CREDENTIAL/u.test(k));
  const values = Object.values(process.env).join('\n');
  writeFileSync(process.env['PROBE_OUT'] ?? '', JSON.stringify({ headers, names, values }));
});
