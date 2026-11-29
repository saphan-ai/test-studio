// The helper for test authors. The system under test must see the step's `traceparent` and
// `baggage`, so that a mock's event and your test's step meet on one correlation id. Node's test
// runner runs each test file in a process of its own and tells the reporter about a test as the
// test is set up, so the reporter starts the step then and writes the two values to a file in the
// directory it names in TESTS_STEP_DIR; a test asks for its own with `traceHeaders(t)`.
import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import path from 'node:path';

/** The environment variable that names the directory the reporter writes the step trace contexts to. */
export const ENV_STEP_DIR = 'TESTS_STEP_DIR';
/** How long a test waits for the reporter to have started its step, unless it says otherwise. */
export const DEFAULT_WAIT_MS = 30_000;
const POLL_MS = 25;

export interface StepTrace {
  traceparent: string;
  baggage: string;
}

/** The parts of Node's TestContext that matter here. */
export interface TestContextLike {
  fullName: string;
}

export interface WaitOptions {
  /** Longest wait, in milliseconds, for the reporter's file to appear. */
  timeoutMs?: number;
  /** The file that defines the test; by default the test file Node started (`process.argv[1]`). */
  file?: string;
}

/** The name of the file that holds one test's trace context: the same on both sides of the process boundary. */
export function stepKey(file: string, fullName: string): string {
  return createHash('sha256').update(`${file}\0${fullName}`).digest('hex').slice(0, 40);
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/**
 * Returns the trace context of the running test, or `undefined` when the tests do not run under
 * the reporter (so the same tests run with or without it). It waits, up to the deadline, for the
 * reporter to have started the step, and fails by name when none comes.
 */
export async function stepTrace(t: TestContextLike, options: WaitOptions = {}): Promise<StepTrace | undefined> {
  const dir = process.env[ENV_STEP_DIR];
  if (dir === undefined || dir === '') return undefined;
  const file = path.resolve(options.file ?? process.argv[1] ?? '');
  const target = path.join(dir, `${stepKey(file, t.fullName)}.json`);
  const deadline = Date.now() + (options.timeoutMs ?? DEFAULT_WAIT_MS);
  for (;;) {
    try {
      return JSON.parse(await readFile(target, 'utf8')) as StepTrace;
    } catch (err) {
      const missing = (err as NodeJS.ErrnoException).code === 'ENOENT';
      if (!missing || Date.now() >= deadline) {
        throw new Error(
          `no trace context for the test "${t.fullName}" of ${file} could be read (${err instanceof Error ? err.message : String(err)}). ` +
            'NEXT — check that the run uses --test-reporter with tests-node-test-reporter, and pass { file: import.meta.filename } when the test is not in the file Node started.',
          { cause: err },
        );
      }
      await sleep(POLL_MS);
    }
  }
}

/**
 * The `traceparent` and `baggage` headers of the running test, to put on every request to the
 * system under test; empty when the tests do not run under the reporter.
 */
export async function traceHeaders(t: TestContextLike, options: WaitOptions = {}): Promise<Record<string, string>> {
  const trace = await stepTrace(t, options);
  return trace === undefined ? {} : { traceparent: trace.traceparent, baggage: trace.baggage };
}
