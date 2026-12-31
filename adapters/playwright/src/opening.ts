// Carries a request of the opening while the calling thread is blocked. Playwright's `onBegin` is
// synchronous and the workers are forked when it returns, so what a test must find in its
// environment has to be known before then. The request is sent by the reporter's own client in a
// worker thread, and this thread waits for it, never longer than the deadline it is given.
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { MessageChannel, receiveMessageOnPort, Worker, type MessagePort } from 'node:worker_threads';
import { CLIENT_WORST_CASE_MS, type Answer, type Request } from './client.ts';

/** Time allowed beside the client's own worst case, for a thread to start. */
const THREAD_MARGIN_MS = 5_000;

/** The longest the reporter waits for the opening: its two requests at the client's worst case. */
export const OPENING_WAIT_MS = 2 * CLIENT_WORST_CASE_MS + THREAD_MARGIN_MS;

/** What the thread is given. */
export interface ThreadData {
  request: Request;
  port: MessagePort;
  done: Int32Array;
}

/** An answer, with the lines the client had to say about it. */
export interface ThreadAnswer {
  answer: Answer;
  lines: string[];
}

/** What the thread sends back. */
export type ThreadMessage = ThreadAnswer | { failure: string };

/** The thread ended without an answer: it failed, died, or did not answer in time. */
export class OpeningError extends Error {}

// The thread's file is this file's neighbour: JavaScript when built, TypeScript in the source tree.
const WORKER_FILE = new URL(`./openingworker${path.extname(fileURLToPath(import.meta.url))}`, import.meta.url);

/** Sends one request from a thread and blocks until its answer is here, or throws OpeningError. */
export function askFromThread(request: Request, timeoutMs: number, file: URL = WORKER_FILE): ThreadAnswer {
  const { port1, port2 } = new MessageChannel();
  const done = new Int32Array(new SharedArrayBuffer(Int32Array.BYTES_PER_ELEMENT));
  const data: ThreadData = { request, port: port2, done };
  // No `env` option: the thread gets a copy of `process.env`, so Node reads the network settings there as it did
  // for the process. The reporter has taken the credentials of the run out of it before anything is sent.
  const thread = new Worker(file, { workerData: data, transferList: [port2] });
  // A thread's error arrives as an event after this call has returned, when it has been reported.
  thread.on('error', () => undefined);
  try {
    Atomics.wait(done, 0, 0, Math.max(0, timeoutMs));
    const message = receiveMessageOnPort(port1)?.message as ThreadMessage | undefined;
    if (message === undefined) throw new OpeningError('no answer in time');
    if ('failure' in message) throw new OpeningError(message.failure);
    return message;
  } finally {
    port1.close();
    void thread.terminate();
  }
}
