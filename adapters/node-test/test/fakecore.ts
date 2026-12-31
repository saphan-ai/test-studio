// A small in-process Test Studio core for the reporter's own tests: it answers the calls of
// specification section 6 and records what it was sent. It checks nothing the conformance suite
// checks; it exists so that a test can look at what the reporter sent.
import { createHash, randomBytes } from 'node:crypto';
import http from 'node:http';
import type { AddressInfo } from 'node:net';

export interface RecordedStep {
  stepId: string;
  correlationId: string;
  traceparent: string;
  result?: string;
  durationMs?: number;
  failure?: string;
}

export interface RecordedEvidence {
  stepId: string;
  kind: string;
  digest: string;
  bytes: Buffer;
}

export interface FakeCore {
  url: string;
  credential: string;
  steps: Map<string, RecordedStep>;
  evidence: RecordedEvidence[];
  events: Array<Record<string, unknown>>;
  closed: Array<Record<string, unknown>>;
  /** Authorization headers seen, in order, with the path they came with. */
  auth: Array<{ path: string; header: string | undefined }>;
  /** Every request seen, as "METHOD path", in order. */
  calls: string[];
  /** The `project` each open or attach carried, in order. */
  projects: unknown[];
  /** The `mocks` each open or attach asked for, in order; undefined when the body had none. */
  mocks: unknown[];
  close(): Promise<void>;
}

/**
 * What a core can be told to get wrong: the start of a step is refused (409), never answered, or accepted
 * and then never answered (`accept-then-drop`: the step exists, the adapter never hears so); the result of
 * a step is refused (422).
 */
export interface FakeOptions {
  startFault?: (stepId: string) => 'refuse' | 'drop' | 'accept-then-drop' | undefined;
  resultFault?: (stepId: string) => 'refuse' | undefined;
  /** The `endpoints` the answer to an open or attach names. */
  endpoints?: Record<string, unknown>;
  /** The open is refused (422) with a reason. */
  refuseOpen?: boolean;
  /** How long the answer to an open or attach is held back, so a caller that does not wait for it is seen. */
  openDelayMs?: number;
}

/** The credential a leg run must present to attach a test run. */
export const LEG_TOKEN = 'leg-token-for-tests';

function body(req: http.IncomingMessage): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    req.on('data', (c: Buffer) => chunks.push(c));
    req.on('end', () => resolve(Buffer.concat(chunks)));
    req.on('error', reject);
  });
}

function send(res: http.ServerResponse, status: number, doc: unknown): void {
  res.writeHead(status, { 'Content-Type': 'application/json' });
  res.end(JSON.stringify(doc));
}

/** Starts a core on loopback. `versions` is what GET /v1/spec serves. */
export async function startFakeCore(versions: string[] = ['v1'], options: FakeOptions = {}): Promise<FakeCore> {
  const credential = `cred-${randomBytes(8).toString('hex')}`;
  const core: FakeCore = {
    url: '', credential, steps: new Map(), evidence: [], events: [], closed: [], auth: [], calls: [], projects: [], mocks: [],
    close: () => new Promise((resolve) => server.close(() => resolve())),
  };
  const server = http.createServer((req, res) => {
    void handle(core, versions, options, req, res).catch((err: unknown) => send(res, 500, { message: String(err), reason_code: 'internal' }));
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
  core.url = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  return core;
}

async function handle(core: FakeCore, versions: string[], options: FakeOptions, req: http.IncomingMessage, res: http.ServerResponse): Promise<void> {
  const path = new URL(req.url ?? '/', 'http://x').pathname;
  const data = await body(req);
  core.auth.push({ path, header: req.headers.authorization });
  core.calls.push(`${req.method ?? ''} ${path}`);
  if (req.method === 'GET' && path === '/v1/spec') return send(res, 200, { versions });
  if (req.method === 'POST' && /^\/v1\/runs\/[^/]+\/test-runs$/u.test(path) && req.headers.authorization !== `Bearer ${LEG_TOKEN}`) {
    return send(res, 401, { message: 'the leg credential is missing or wrong', reason_code: 'credential-refused' });
  }
  if (req.method === 'POST' && (path === '/v1/test-runs' || /^\/v1\/runs\/[^/]+\/test-runs$/u.test(path))) {
    const asked = JSON.parse(data.toString('utf8')) as Record<string, unknown>;
    core.projects.push(asked['project']);
    core.mocks.push(asked['mocks']);
    if (options.openDelayMs !== undefined) await new Promise((resolve) => setTimeout(resolve, options.openDelayMs));
    if (options.refuseOpen === true) return send(res, 422, { message: 'no such mock', reason_code: 'request-invalid' });
    return send(res, 201, { test_run_id: 'tr-fake0001', run_id: 'run-fake0001', credential: core.credential, ...(options.endpoints === undefined ? {} : { endpoints: options.endpoints }) });
  }
  const m = /^\/v1\/test-runs\/tr-fake0001\/(steps|step-results|events|close)$/u.exec(path);
  const doc = data.length > 0 && req.method === 'POST' ? (JSON.parse(data.toString('utf8')) as Record<string, unknown>) : {};
  if (req.method === 'POST' && m?.[1] === 'steps') {
    const stepId = String(doc['step_id']);
    const fault = options.startFault?.(stepId);
    if (fault === 'refuse') return send(res, 409, { message: 'step already started', reason_code: 'step-already-started' });
    if (fault === 'drop') {
      req.socket.destroy();
      return;
    }
    // Like the real core, a step_id that was started once cannot be started again.
    if (core.steps.has(stepId)) return send(res, 409, { message: 'step already started', reason_code: 'step-already-started' });
    const correlationId = randomBytes(16).toString('hex');
    const traceparent = `00-${correlationId}-${randomBytes(8).toString('hex')}-01`;
    core.steps.set(stepId, { stepId, correlationId, traceparent });
    if (fault === 'accept-then-drop') {
      req.socket.destroy();
      return;
    }
    return send(res, 201, { step_id: stepId, correlation_id: correlationId, traceparent, baggage: `mocks.run=run-fake0001,mocks.step=${stepId}` });
  }
  if (req.method === 'POST' && m?.[1] === 'step-results') {
    const step = core.steps.get(String(doc['step_id']));
    if (step === undefined) return send(res, 422, { message: 'unknown step', reason_code: 'step-unknown' });
    if (options.resultFault?.(step.stepId) === 'refuse') return send(res, 422, { message: 'result refused', reason_code: 'result-invalid' });
    Object.assign(step, { result: doc['result'], durationMs: doc['duration_ms'], failure: doc['failure'] });
    return send(res, 200, {});
  }
  if (req.method === 'POST' && m?.[1] === 'events') {
    core.events.push(doc);
    return send(res, 202, {});
  }
  if (req.method === 'POST' && m?.[1] === 'close') {
    core.closed.push(doc);
    // Like the real core, the verdict is counted again from the steps it accepted, not taken from the adapter.
    const results = [...core.steps.values()].map((s) => s.result);
    const verdict = results.includes('error') ? 'error' : results.includes('fail') ? 'fail' : 'pass';
    return send(res, 200, { schema: 'tests.run-result/v1', run_id: 'run-fake0001', test_run_id: 'tr-fake0001', project: 'fake', verdict, counts: doc['counts'], evidence_line: `- evidence: test-studio-run run-fake0001/tr-fake0001 verdict=${verdict} events=sha256:${'0'.repeat(64)}` });
  }
  const ev = /^\/v1\/test-runs\/tr-fake0001\/evidence\/([0-9a-f]{64})$/u.exec(path);
  if (req.method === 'PUT' && ev?.[1] !== undefined) {
    const digest = createHash('sha256').update(data).digest('hex');
    if (digest !== ev[1]) return send(res, 422, { message: 'digest mismatch', reason_code: 'evidence-digest-mismatch' });
    core.evidence.push({ stepId: String(req.headers['tests-step-id']), kind: String(req.headers['tests-evidence-kind']), digest, bytes: data });
    return send(res, 200, {});
  }
  return send(res, 404, { message: 'no such call', reason_code: 'request-invalid' });
}
