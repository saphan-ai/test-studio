// How an event of Node's test runner becomes a step result (specification section 6.1), and how a
// test is named.
import path from 'node:path';
import type { StepResultKind } from './wire.ts';

/** The error Node's runner attaches to a failed test. `cause` is what the test threw. */
export interface ErrorLike {
  failureType?: string | undefined;
  code?: string | undefined;
  message?: string | undefined;
  cause?: unknown;
}

/** The parts of the data of a `test:pass` or `test:fail` event that matter here. */
export interface TestEventData {
  name: string;
  nesting: number;
  testId?: number | undefined;
  parentId?: number | undefined;
  file?: string | undefined;
  entryFile?: string | undefined;
  skip?: string | boolean | undefined;
  todo?: string | boolean | undefined;
  details: { duration_ms: number; type?: string | undefined; error?: ErrorLike | undefined };
}

export interface Mapped {
  result: StepResultKind;
  /** Text for fail and error; empty otherwise. */
  failure: string;
}

const ANSI = /\u001b\[[0-9;]*[A-Za-z]/g;
const NO_TEXT = 'the test did not pass and left no error text';
export const MAX_STEP_ID_CHARS = 128;

/** Removes terminal colour codes, which are noise in a stored failure. */
export function stripAnsi(text: string): string {
  return text.replace(ANSI, '');
}

/** The text of what a test threw: its message, or the thrown value itself. */
export function errorText(error: ErrorLike | undefined): string {
  if (error === undefined) return '';
  const cause = error.cause;
  let text = '';
  if (typeof cause === 'string') {
    text = cause;
  } else if (cause !== null && typeof cause === 'object') {
    const message = (cause as { message?: unknown }).message;
    text = typeof message === 'string' ? message : '';
    if (text === '' && typeof (cause as { stack?: unknown }).stack === 'string') text = (cause as { stack: string }).stack;
  } else if (cause !== undefined && cause !== null) {
    text = String(cause);
  }
  if (text === '') text = error.message ?? '';
  return stripAnsi(text).trim();
}

/**
 * Maps a finished test to one result. A failed assertion or a thrown error is `fail`. A test that
 * could not be judged (its hook failed, it timed out, it was cancelled) is `error`: the test did
 * not say the system is wrong, the run could not judge it. A skipped test is `skip`. A test marked
 * `todo` that fails does not fail Node's own run, so it is a `skip` here and never a `fail`.
 */
export function mapOutcome(kind: 'pass' | 'fail', data: TestEventData): Mapped {
  if (kind === 'pass') {
    return data.skip !== undefined && data.skip !== false ? { result: 'skip', failure: '' } : { result: 'pass', failure: '' };
  }
  if (data.todo !== undefined && data.todo !== false) return { result: 'skip', failure: '' };
  const error = data.details.error;
  const text = errorText(error) || NO_TEXT;
  switch (error?.failureType) {
    case 'subtestsFailed':
      return { result: 'fail', failure: `a subtest failed: ${text}` };
    case 'testTimeoutFailure':
      return { result: 'error', failure: `the test timed out: ${text}` };
    case 'hookFailed':
      return { result: 'error', failure: `a hook failed, so the test could not be judged: ${text}` };
    case 'cancelledByParent':
    case 'abortedByParent':
      return { result: 'error', failure: `the test was cancelled before it finished: ${text}` };
    case undefined:
    case 'testCodeFailure':
      return { result: 'fail', failure: text };
    default:
      return { result: 'error', failure: `the test runner could not judge the test (${error?.failureType ?? 'unknown'}): ${text}` };
  }
}

/** The name of a test: its file, relative to `cwd`, and its titles from the outermost one, joined with ` > `. */
export function displayName(file: string, titles: readonly string[], cwd: string = process.cwd()): string {
  const relative = path.relative(cwd, file);
  const shown = relative === '' || relative.startsWith('..') ? file : relative;
  return [shown.split(path.sep).join('/'), ...titles.filter((t) => t !== '')].join(' > ');
}

/** A step_id of at most 128 characters, unique in the run: a cut or repeated id gets a counter. */
export function uniqueStepId(display: string, used: Set<string>): string {
  // The id travels in an HTTP header (Tests-Step-Id), so it holds printable ASCII only.
  const ascii = display.replace(/[^\x20-\x7E]/gu, '_').trim();
  const base = ascii.slice(0, MAX_STEP_ID_CHARS - 8);
  let id = ascii.length > MAX_STEP_ID_CHARS ? base : ascii;
  for (let n = 2; used.has(id); n++) id = `${base}~${n}`;
  used.add(id);
  return id;
}
