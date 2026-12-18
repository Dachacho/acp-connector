import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const here = dirname(fileURLToPath(import.meta.url));
export const E2E_ROOT = resolve(here, '..');
export const REPO_ROOT = resolve(E2E_ROOT, '..');
export const BIN_DIR = join(E2E_ROOT, '.bin');
export const SERVER_BIN = join(BIN_DIR, 'e2e-server');
export const DEMO_BIN = join(BIN_DIR, 'e2e-demo');
