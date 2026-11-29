import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: '.',
  outputDir: '../../../test-results/named',
  reporter: [['../../../dist/index.js', { project: 'from-option' }]],
});
