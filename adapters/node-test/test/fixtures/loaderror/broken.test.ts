import { test } from 'node:test';
import './does-not-exist.ts';

test('never registered', () => {});
