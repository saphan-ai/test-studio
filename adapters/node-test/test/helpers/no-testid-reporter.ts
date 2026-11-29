// A reporter that gives the real one events without `testId`, as a Node that lacks the field would.
import reporter, { type RunnerEvent } from '../../src/reporter.ts';

export default async function* withoutTestId(source: AsyncIterable<RunnerEvent>): AsyncGenerator<string, void> {
  async function* stripped(): AsyncGenerator<RunnerEvent> {
    for await (const event of source) {
      const data = event.data;
      if (data !== null && typeof data === 'object') {
        const rest = { ...(data as Record<string, unknown>) };
        delete rest['testId'];
        yield { type: event.type, data: rest };
      } else {
        yield event;
      }
    }
  }
  yield* reporter(stripped());
}
