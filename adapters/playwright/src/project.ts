// How the test run is named: the project the core records.
import path from 'node:path';

/**
 * The project of a run: `TESTS_PROJECT` when it is set and not empty (sent unchanged, specification
 * 1.3 section 4), else the `project` option, else the name of the directory that holds the
 * configuration.
 */
export function projectName(env: Record<string, string>, option: string | undefined, rootDir: string): string {
  const given = env['TESTS_PROJECT'];
  if (given !== undefined && given !== '') return given;
  return option ?? path.basename(rootDir);
}
