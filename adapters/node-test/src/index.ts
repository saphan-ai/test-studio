// tests-node-test-reporter: a reporter of Node's built-in test runner for Test Studio.
//
//   node --test --test-reporter=tests-node-test-reporter
//
// Tests import their helper from 'tests-node-test-reporter/tracectx', never from here: loading
// this module is what prepares the run.
export { default } from './reporter.ts';
