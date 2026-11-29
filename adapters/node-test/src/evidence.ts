// Evidence: Node's test runner records no screenshots or traces, so what a step carries is its
// log, turned into the content-addressed item of specification section 6.2.
import { createHash } from 'node:crypto';
import type { EvidenceKind } from './wire.ts';

export interface EvidenceItem {
  name: string;
  kind: EvidenceKind;
  bytes: Buffer;
  /** Lowercase hex SHA-256 of `bytes`: the exact bytes that are sent. */
  digest: string;
}

/** The largest log the reporter uploads for one step, in bytes. */
export const MAX_LOG_BYTES = 1 << 20;

export function sha256(bytes: Uint8Array): string {
  return createHash('sha256').update(bytes).digest('hex');
}

/** Cuts text to at most `max` bytes of UTF-8, saying so at the end. */
export function truncateBytes(text: string, max: number): string {
  const mark = '\n…[truncated]';
  const buf = Buffer.from(text, 'utf8');
  if (buf.byteLength <= max) return text;
  return `${buf.subarray(0, max - Buffer.byteLength(mark)).toString('utf8').replace(/�+$/u, '')}${mark}`;
}

/** The log of a step: the lines joined, credentials removed first, and cut at `maxBytes`. */
export function buildLog(lines: readonly string[], redact: (text: string) => string, maxBytes: number = MAX_LOG_BYTES): EvidenceItem {
  const bytes = Buffer.from(truncateBytes(redact(`${lines.join('\n')}\n`), maxBytes), 'utf8');
  return { name: 'log', kind: 'log', bytes, digest: sha256(bytes) };
}
