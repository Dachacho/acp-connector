import { test, expect } from '@playwright/test';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, existsSync, statSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { extname, join, normalize } from 'node:path';
import { REPO_ROOT } from './paths.mjs';

// The site's clickable demo: the real web UI replaying a recording of the real
// server (e2e/demo), assembled by site/demo/build.sh and served from a
// sub-path like GitHub Pages. Nothing may reach a real /api.

const TYPES = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.json': 'application/json', '.svg': 'image/svg+xml', '.woff2': 'font/woff2' };

let dir;
let server;
let base;

test.beforeAll(async () => {
  dir = mkdtempSync(join(tmpdir(), 'ramen-demo-'));
  const fixture = join(dir, 'fixture.json');
  execFileSync('go', ['run', './e2e/demo', '-fast', '-out', fixture], { cwd: REPO_ROOT, stdio: 'pipe' });
  execFileSync('sh', ['site/demo/build.sh', join(dir, 'ramen', 'demo')], {
    cwd: REPO_ROOT,
    stdio: 'pipe',
    env: { ...process.env, DEMO_FIXTURE: fixture },
  });
  server = createServer((req, res) => {
    let path = normalize(decodeURIComponent(new URL(req.url, 'http://x').pathname));
    if (path.endsWith('/')) path += 'index.html';
    const file = join(dir, path);
    if (!file.startsWith(dir) || !existsSync(file) || !statSync(file).isFile()) {
      res.writeHead(404).end('not found');
      return;
    }
    res.writeHead(200, { 'Content-Type': TYPES[extname(file)] || 'application/octet-stream' });
    res.end(readFileSync(file));
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  base = `http://127.0.0.1:${server.address().port}/ramen/demo/`;
});

test.afterAll(async () => {
  await new Promise(resolve => server?.close(resolve));
  if (dir) rmSync(dir, { recursive: true, force: true });
});

test('demo: opens on the delegation thread, replays a reply, never calls a real api', async ({ page }) => {
  const apiRequests = [];
  const errors = [];
  page.on('request', (req) => { if (new URL(req.url()).pathname.includes('/api/')) apiRequests.push(req.url()); });
  page.on('pageerror', (err) => errors.push(err.message));

  await page.goto(base);
  await expect(page.locator('.demo-bar')).toContainText('get ramen');
  await expect(page).toHaveTitle(/readme vs the real flags/);
  await expect(page.locator('#sidebar .thread-row')).toHaveCount(4);
  await expect(page.locator('.msg-assistant').first()).toContainText('handing it to claude');

  // The delegated child is reachable from the subagents pane.
  await page.locator('#subagentBar').click();
  await expect(page.getByText('readme matches the flags')).toBeVisible();
  await page.keyboard.press('Escape');

  await page.locator('#promptInput').fill('add a --mild flag too');
  await page.locator('#sendBtn').click();
  await expect(page.locator('.msg-assistant').last()).toContainText('this is the demo', { timeout: 15_000 });
  await expect(page.locator('.msg-user').filter({ hasText: 'add a --mild flag too' })).toHaveCount(1);

  // A thread made in the demo starts clean.
  await page.locator('#newThreadBtn').click();
  await page.locator('#promptInput').fill('hi');
  await page.locator('#sendBtn').click();
  await expect(page.locator('.msg-assistant').last()).toContainText('this is the demo', { timeout: 15_000 });
  await expect(page.getByText('Revert unavailable')).toHaveCount(0);

  expect(apiRequests).toEqual([]);
  expect(errors).toEqual([]);
});
