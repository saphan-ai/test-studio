// How the project of a test run is named: package.json, else the directory.
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { describe, test } from 'node:test';
import { MAX_PROJECT_CHARS, projectName } from '../src/project.ts';

function withDir<T>(body: (dir: string) => T): T {
  const dir = mkdtempSync(path.join(tmpdir(), 'tests-node-test-'));
  try {
    return body(dir);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

describe('the name of the project', () => {
  test('TESTS_PROJECT, when non-empty, names the project over the package and the directory', () => {
    withDir((dir) => {
      writeFileSync(path.join(dir, 'package.json'), JSON.stringify({ name: 'from-package' }));
      assert.equal(projectName({ TESTS_PROJECT: 'p1' }, dir), 'p1');
      const own = path.join(dir, 'my-service');
      mkdirSync(own);
      assert.equal(projectName({ TESTS_PROJECT: 'p1' }, own), 'p1');
    });
  });

  test('TESTS_PROJECT is sent unchanged, even over the limit (the core refuses it)', () => {
    const long = ` ${'y'.repeat(MAX_PROJECT_CHARS + 20)} `;
    assert.equal(projectName({ TESTS_PROJECT: long }, process.cwd()), long);
  });

  test('an empty TESTS_PROJECT is the same as none', () => {
    withDir((dir) => {
      writeFileSync(path.join(dir, 'package.json'), JSON.stringify({ name: 'from-package' }));
      assert.equal(projectName({ TESTS_PROJECT: '' }, dir), 'from-package');
      assert.equal(projectName({}, dir), 'from-package');
    });
  });

  test('else the name in package.json', () => {
    withDir((dir) => {
      writeFileSync(path.join(dir, 'package.json'), JSON.stringify({ name: 'from-package' }));
      assert.equal(projectName({}, dir), 'from-package');
    });
  });

  test('else the directory, and an unreadable or nameless package.json falls through to it', () => {
    withDir((dir) => {
      const own = path.join(dir, 'my-service');
      mkdirSync(own);
      assert.equal(projectName({}, own), 'my-service');
      writeFileSync(path.join(own, 'package.json'), '{ not json');
      assert.equal(projectName({}, own), 'my-service');
      writeFileSync(path.join(own, 'package.json'), JSON.stringify({ name: '' }));
      assert.equal(projectName({}, own), 'my-service');
    });
  });

  test('a name is never empty and never longer than the limit', () => {
    assert.notEqual(projectName({}, path.parse(process.cwd()).root), '');
    withDir((dir) => {
      writeFileSync(path.join(dir, 'package.json'), JSON.stringify({ name: 'x'.repeat(500) }));
      assert.equal([...projectName({}, dir)].length, MAX_PROJECT_CHARS);
    });
  });
});
