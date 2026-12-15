// Compiles e2e/server once per run into e2e/.bin (gitignored). The production
// binary (cmd/server) and embedded web assets are untouched.
import { execFileSync } from 'node:child_process';
import { mkdirSync } from 'node:fs';
import { SERVER_BIN, REPO_ROOT, BIN_DIR } from './tests/paths.mjs';

export default function globalSetup() {
  mkdirSync(BIN_DIR, { recursive: true });
  execFileSync('go', ['build', '-o', SERVER_BIN, './e2e/server'], {
    cwd: REPO_ROOT,
    stdio: 'inherit',
  });
}
