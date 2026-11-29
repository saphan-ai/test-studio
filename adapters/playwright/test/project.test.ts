// How the project of a test run is named: TESTS_PROJECT, else the option, else the directory.
import assert from 'node:assert/strict';
import { describe, test } from 'node:test';
import { projectName } from '../src/project.ts';

describe('the name of the project', () => {
  test('TESTS_PROJECT, when non-empty, names the project over the option and the directory', () => {
    assert.equal(projectName({ TESTS_PROJECT: 'p1' }, 'from-option', '/work/my-service'), 'p1');
    assert.equal(projectName({ TESTS_PROJECT: 'p1' }, undefined, '/work/my-service'), 'p1');
  });

  test('the resolver passes TESTS_PROJECT through unchanged, even over the 128-character limit of the core (the core refusal is not tested here)', () => {
    const long = ` ${'y'.repeat(150)} `;
    assert.equal(projectName({ TESTS_PROJECT: long }, 'from-option', '/work/my-service'), long);
  });

  test('an empty TESTS_PROJECT is the same as none', () => {
    assert.equal(projectName({ TESTS_PROJECT: '' }, 'from-option', '/work/my-service'), 'from-option');
    assert.equal(projectName({ TESTS_PROJECT: '' }, undefined, '/work/my-service'), 'my-service');
  });

  test('else the option, else the directory that holds the configuration', () => {
    assert.equal(projectName({}, 'from-option', '/work/my-service'), 'from-option');
    assert.equal(projectName({}, undefined, '/work/my-service'), 'my-service');
  });
});
