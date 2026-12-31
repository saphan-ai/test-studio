import { defineConfig } from '@playwright/test';

// The mocks the reporter asks for come from the test that runs this fixture, as a comma list.
const mocks = process.env['FIXTURE_MOCKS'];

export default defineConfig({
  testDir: '.',
  outputDir: '../../../test-results/mocks',
  workers: 1,
  projects: [{ name: 'one' }, { name: 'two' }],
  reporter: [['../../../dist/index.js', mocks === undefined ? {} : { mocks: mocks.split(',') }]],
});
