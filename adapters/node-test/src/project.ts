// How the test run is named: the core wants a project of 1 to 128 characters.
import { readFileSync } from 'node:fs';
import path from 'node:path';

export const MAX_PROJECT_CHARS = 128;
const UNNAMED = 'unnamed-project';

function cut(name: string): string {
  return [...name.trim()].slice(0, MAX_PROJECT_CHARS).join('').trim();
}

/** The `name` of the package.json in `dir`, or '' when there is none or it names nothing. */
function packageName(dir: string): string {
  try {
    const name = (JSON.parse(readFileSync(path.join(dir, 'package.json'), 'utf8')) as { name?: unknown }).name;
    return typeof name === 'string' ? name : '';
  } catch {
    return '';
  }
}

/**
 * The project of a run: `TESTS_PROJECT` when it is set and not empty (sent unchanged, specification
 * 1.3 section 4), else the package's name, else the directory's; never empty.
 */
export function projectName(env: Record<string, string>, cwd: string): string {
  const given = env['TESTS_PROJECT'];
  if (given !== undefined && given !== '') return given;
  for (const candidate of [packageName(cwd), path.basename(cwd)]) {
    const name = cut(candidate);
    if (name !== '') return name;
  }
  return UNNAMED;
}
