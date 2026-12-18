// Compiles e2e/server and the demo recorder once per run into e2e/.bin
// (gitignored), so no spec compiles while others run. The production
// binary (cmd/ramen) and embedded web assets are untouched.
import { execFileSync } from 'node:child_process';
import { mkdirSync } from 'node:fs';
import { SERVER_BIN, DEMO_BIN, REPO_ROOT, BIN_DIR } from './tests/paths.mjs';

export default function globalSetup() {
  mkdirSync(BIN_DIR, { recursive: true });
  execFileSync('go', ['build', '-o', SERVER_BIN, './e2e/server'], {
    cwd: REPO_ROOT,
    stdio: 'inherit',
  });
  execFileSync('go', ['build', '-o', DEMO_BIN, './e2e/demo'], {
    cwd: REPO_ROOT,
    stdio: 'inherit',
  });
}
