// The thread that carries one request of the opening while the main thread waits for it (see
// opening.ts). It runs the reporter's own HTTP client and judges nothing. It has the environment of
// the process, from which the reporter has removed the credentials, and it is given no credential.
// It hands back what the client would have printed: the console of a thread does not arrive while
// the main thread is blocked.
import { workerData } from 'node:worker_threads';
import { CoreClient } from './client.ts';
import type { ThreadData, ThreadMessage } from './opening.ts';

const { request, port, done } = workerData as ThreadData;
const lines: string[] = [];
let message: ThreadMessage;
try {
  // Nothing to redact here: the request holds no credential, and the reporter redacts each line.
  const client = new CoreClient({ redact: (text) => text, say: (line) => lines.push(line) });
  message = { answer: await client.send(request), lines };
} catch (err) {
  message = { failure: err instanceof Error ? err.message : String(err) };
}
port.postMessage(message);
Atomics.store(done, 0, 1);
Atomics.notify(done, 0);
