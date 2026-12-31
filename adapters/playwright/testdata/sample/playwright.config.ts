import { defineConfig } from '@playwright/test';

// The sample project the conformance suite runs the reporter over: five items (a passing, a
// failing and a skipped test, one whose fixture fails before its body runs, and one that calls its
// mock, skipped in a run that has none). It needs no browser, so it runs wherever Playwright's test
// runner does.
export default defineConfig({
  testDir: '.',
  outputDir: '../../test-results/sample',
  reporter: [['../../dist/index.js', { mocks: ['sample-http'] }]],
  retries: 0,
  use: { trace: 'on' },
});
