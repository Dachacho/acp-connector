// Shared Playwright fixtures: a per-test e2e/server daemon (temp SQLite DB,
// ephemeral port) and a strict page-error guard.
import { test as base, expect } from '@playwright/test';
import { execFileSync, spawn } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { SERVER_BIN } from './paths.mjs';

const START_TIMEOUT_MS = 10_000;
const LISTEN_PREFIX = 'E2E_LISTENING ';

/* Errors the browser legitimately logs while the daemon is intentionally down:
   failed fetch/EventSource requests to the dead port. */
const TRANSIENT_NETWORK = /net::ERR_(CONNECTION_REFUSED|CONNECTION_RESET|EMPTY_RESPONSE|CONNECTION_CLOSED|INCOMPLETE_CHUNKED_ENCODING|NETWORK_CHANGED)|Failed to load resource|Failed to fetch|EventSource/i;

export class Daemon {
  /** @param {string[]} [extraArgs] extra e2e-server flags */
  constructor(extraArgs = []) {
    this.extraArgs = extraArgs;
    this.dir = mkdtempSync(join(tmpdir(), 'acp-e2e-'));
    this.db = join(this.dir, 'state.db');
    this.workspace = join(this.dir, 'workspace');
    mkdirSync(this.workspace, { recursive: true });
    // A real git repo, like a user's project: the UI's diff badge probes git.
    writeFileSync(join(this.workspace, 'README.md'), '# e2e workspace\n');
    const git = (...args) => execFileSync('git', ['-c', 'user.name=e2e', '-c', 'user.email=e2e@example.invalid', '-c', 'commit.gpgsign=false', ...args], { cwd: this.workspace, stdio: 'ignore' });
    git('init', '-q');
    git('add', '.');
    git('commit', '-q', '-m', 'init');
    this.port = 0;
    this.url = '';
    this.proc = null;
    this.exited = null;
    this.logs = [];
  }

  /** Start (or restart) the daemon. Reuses the previous port once bound. */
  async start() {
    let lastErr;
    // A just-killed listener may need a beat before the port is bindable again.
    for (let attempt = 0; attempt < 5; attempt++) {
      try {
        await this.#spawnOnce();
        return this.url;
      } catch (err) {
        lastErr = err;
        if (!this.port) break;
        await new Promise((r) => setTimeout(r, 100 * (attempt + 1)));
      }
    }
    throw lastErr;
  }

  #spawnOnce() {
    const addr = `127.0.0.1:${this.port}`;
    const proc = spawn(SERVER_BIN, ['-db', this.db, '-addr', addr, '-project-root', this.workspace, ...this.extraArgs], {
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    this.proc = proc;
    this.exited = new Promise((resolve) => proc.once('exit', (code, signal) => resolve({ code, signal })));
    createInterface({ input: proc.stderr }).on('line', (line) => this.logs.push(line));

    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        proc.kill('SIGKILL');
        reject(new Error(`e2e-server did not start within ${START_TIMEOUT_MS}ms\n${this.logs.join('\n')}`));
      }, START_TIMEOUT_MS);
      const onExit = (code, signal) => {
        clearTimeout(timer);
        reject(new Error(`e2e-server exited before listening (code=${code} signal=${signal})\n${this.logs.join('\n')}`));
      };
      proc.once('exit', onExit);
      createInterface({ input: proc.stdout }).on('line', (line) => {
        this.logs.push(line);
        if (!line.startsWith(LISTEN_PREFIX)) return;
        clearTimeout(timer);
        proc.off('exit', onExit);
        this.url = line.slice(LISTEN_PREFIX.length).trim();
        this.port = Number(new URL(this.url).port);
        resolve(this.url);
      });
    });
  }

  /** Hard-kill the daemon (simulates a crash) and wait for the exit. */
  async kill() {
    if (!this.proc || this.proc.exitCode !== null || this.proc.signalCode !== null) return;
    this.proc.kill('SIGKILL');
    await this.exited;
  }

  /** Graceful SIGTERM shutdown with a SIGKILL fallback. */
  async stop() {
    if (!this.proc || this.proc.exitCode !== null || this.proc.signalCode !== null) return;
    this.proc.kill('SIGTERM');
    const timeout = new Promise((r) => setTimeout(() => r('timeout'), 4_000));
    if ((await Promise.race([this.exited, timeout])) === 'timeout') await this.kill();
  }

  async api(path, init = {}) {
    const res = await fetch(this.url + path, {
      ...init,
      headers: { 'Content-Type': 'application/json', ...(init.headers || {}) },
    });
    if (!res.ok) throw new Error(`${init.method || 'GET'} ${path}: ${res.status} ${await res.text()}`);
    return res.json();
  }
}

export const test = base.extend({
  /* Extra e2e-server flags, set per spec with test.use({ daemonArgs: [...] }). */
  daemonArgs: [[], { option: true }],

  daemon: async ({ daemonArgs }, use, testInfo) => {
    const daemon = new Daemon(daemonArgs);
    await daemon.start();
    try {
      await use(daemon);
    } finally {
      await daemon.stop();
      if (testInfo.status !== testInfo.expectedStatus) {
        await testInfo.attach('e2e-server.log', { body: daemon.logs.join('\n'), contentType: 'text/plain' });
      }
      rmSync(daemon.dir, { recursive: true, force: true });
    }
  },

  /* Strict error guard. Every uncaught page error or console.error fails the
     test; `allowTransientNetwork` only tolerates dead-daemon network noise. */
  errors: async ({ page }, use) => {
    const seen = [];
    let transientAllowed = false;
    page.on('pageerror', (err) => seen.push(`pageerror: ${err.stack || err.message}`));
    page.on('console', (msg) => {
      if (msg.type() !== 'error') return;
      const text = msg.text();
      if (transientAllowed && TRANSIENT_NETWORK.test(text)) return;
      seen.push(`console.error: ${text}`);
    });
    page.on('crash', () => seen.push('page crashed'));
    /* Chromium's "Failed to load resource" console line omits the URL; record
       failed responses so a guard failure names the offending request. */
    page.on('response', (res) => {
      if (res.status() < 400) return;
      if (transientAllowed && res.status() >= 500) return;
      seen.push(`http ${res.status()}: ${res.request().method()} ${res.url()}`);
    });
    const guard = {
      list: seen,
      allowTransientNetwork(on) { transientAllowed = Boolean(on); },
      expectNone() { expect(seen, 'page errors / console.error').toEqual([]); },
    };
    await use(guard);
    guard.expectNone();
  },

  /* Point the draft composer at the daemon's temp workspace so thread
     creation never depends on the developer's real folders. */
  app: async ({ page, daemon, errors }, use) => {
    await page.addInitScript((cwd) => {
      try { localStorage.setItem('ramen.cwd', cwd); } catch { /* ignore */ }
    }, daemon.workspace);
    const app = {
      async open() {
        await page.goto(daemon.url + '/');
        await expect(page.locator('#sidebar')).toBeVisible();
        await expect(page.locator('#newThreadBtn')).toBeVisible();
        errors.expectNone();
      },
      /** Start a new thread via the UI and send its first prompt. */
      async newThread(prompt) {
        await page.locator('#newThreadBtn').click();
        await expect(page.locator('#threadTitle')).toHaveText('New thread');
        await expect(page.locator('#composer')).toBeVisible();
        await expect(page.locator('#draftCwdLabel')).toHaveText('workspace');
        await app.send(prompt);
        await expect(page).toHaveURL(/thr_/);
      },
      async send(prompt) {
        const input = page.locator('#promptInput');
        await expect(input).toBeEnabled();
        await input.fill(prompt);
        await page.locator('#sendBtn').click();
      },
      currentThreadId() {
        const match = /thr_[0-9a-f]+/.exec(page.url());
        return match ? match[0] : '';
      },
      async expectSettled() {
        // Right after a send, nothing streams yet and Cancel is not shown, so
        // the checks below would pass before the turn even starts. Wait until
        // the newest message is no longer the user's own bubble first.
        await expect.poll(() => page.evaluate(() => {
          const msgs = document.querySelectorAll('#messagesInner .msg');
          return msgs.length === 0 || !msgs[msgs.length - 1].classList.contains('msg-user');
        })).toBe(true);
        await expect(page.locator('.msg-assistant.is-streaming')).toHaveCount(0);
        await expect(page.locator('#cancelBtn')).toBeHidden();
        await expect(page.locator('#promptInput')).toBeEnabled();
      },
    };
    await use(app);
  },
});

export { expect };
