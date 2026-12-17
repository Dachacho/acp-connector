import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

const MOBILE_IDS = [
  'mobileStatusPill',
  'mobileEnableSwitch',
  'mobileModeTailscale',
  'mobileModeLan',
  'mobileHint',
  'mobileInstallTip',
  'mobileQrCard',
  'mobileQrBox',
  'mobilePairCode',
  'mobileUrlText',
  'mobileExpiry',
];

function installMobileDom() {
  const nodes = new Map();
  for (const id of MOBILE_IDS) {
    const node = app.document.createElement('div');
    node.id = id;
    nodes.set(id, node);
  }
  /* Simulate input/radio controls for checked/disabled state updates. */
  nodes.get('mobileModeTailscale').checked = false;
  nodes.get('mobileModeLan').checked = false;
  app.document.getElementById = (id) => nodes.get(id) || null;
  return nodes;
}

function resetLocation() {
  app.location.hash = '';
  app.location.pathname = '/';
  app.location.search = '';
  app.state.token = '';
  app.state.tokenPrompted = false;
}

test('parsePairHash parses #pair= and ignores other hash parameters', () => {
  assert.equal(app.parsePairHash('#pair=abc123'), 'abc123');
  assert.equal(app.parsePairHash('#foo=1&pair=  xyz  '), 'xyz');
  assert.equal(app.parsePairHash('#pair=abc&other=1'), 'abc');
  assert.equal(app.parsePairHash('#pair=abc%2Fdef'), 'abc/def');
  assert.equal(app.parsePairHash('#pair='), '');
  assert.equal(app.parsePairHash('#t=thread-1'), '');
  assert.equal(app.parsePairHash(''), '');
  assert.equal(app.parsePairHash(null), '');
});

test('handleInitialPairing strips the hash, exchanges the code, and persists the token', async () => {
  resetLocation();
  app.location.hash = '#pair=code-123';
  app.location.pathname = '/app';
  app.location.search = '?thread=t1';

  const calls = [];
  app.setFetch(async (path, init) => {
    calls.push({ path, init });
    return new Response(JSON.stringify({ token: 'tok-abc' }), {
      status: 200,
      headers: { 'content-type': 'application/json' },
    });
  });

  const result = await app.handleInitialPairing();

  assert.equal(result.paired, true);
  assert.equal(result.error, undefined);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].path, '/api/mobile/pair/exchange');
  assert.equal(calls[0].init.method, 'POST');
  assert.equal(calls[0].init.body, JSON.stringify({ code: 'code-123' }));
  assert.equal(app.state.token, 'tok-abc');
  assert.equal(app.localStorage.getItem('ramen.token'), 'tok-abc');
  assert.equal(app.location.hash, '');
  assert.equal(app.location.pathname, '/app');
  assert.equal(app.location.search, '?thread=t1');
});

test('handleInitialPairing takes a #token= link without a network call and strips it', async () => {
  resetLocation();
  app.location.hash = '#token=tok-from-startup-link';
  app.location.pathname = '/';
  let called = false;
  app.setFetch(async () => {
    called = true;
    return new Response('{}', { status: 200 });
  });

  const result = await app.handleInitialPairing();

  assert.equal(result.paired, true);
  assert.equal(called, false);
  assert.equal(app.state.token, 'tok-from-startup-link');
  assert.equal(app.localStorage.getItem('ramen.token'), 'tok-from-startup-link');
  assert.equal(app.location.hash, '');
  assert.equal(app.parseTokenHash('#pair=abc'), '');
  assert.equal(app.parseTokenHash('#token=a%2Fb&t=1'), 'a/b');
});

test('handleInitialPairing does nothing without a pair hash', async () => {
  resetLocation();
  app.location.hash = '#t=thread-1';
  let called = false;
  app.setFetch(async () => {
    called = true;
    return new Response('{}', { status: 200 });
  });

  const result = await app.handleInitialPairing();

  assert.equal(result.paired, false);
  assert.equal(result.error, '');
  assert.equal(called, false);
  assert.equal(app.location.hash, '#t=thread-1');
});

test('handleInitialPairing reports exchange errors and leaves the token untouched', async () => {
  resetLocation();
  app.state.token = 'old-token';
  app.location.hash = '#pair=expired-code';
  app.setFetch(async () => new Response(JSON.stringify({ error: 'invalid or expired code' }), {
    status: 400,
    headers: { 'content-type': 'application/json' },
  }));

  const result = await app.handleInitialPairing();

  assert.equal(result.paired, false);
  assert.match(result.error, /invalid or expired code/);
  assert.equal(app.state.token, 'old-token');
  assert.equal(app.location.hash, '');
});

test('renderMobileModal renders enabled status, mode controls, QR fallback, url, and expiry', () => {
  const nodes = installMobileDom();
  const svg = '<svg viewBox="0 0 10 10"><rect width="10" height="10"/></svg>';
  const expiresAt = new Date(Date.now() + 10 * 60 * 1000).toISOString();

  app.renderMobileModal({
    enabled: true,
    mode: 'tailscale',
    url: 'https://box.tailnet.ts.net',
    error: '',
    tailscale: { installed: true, running: true, dnsName: 'box.tailnet.ts.net', error: '' },
    lan: { available: true, ip: '192.168.1.20' },
    pairing: { code: 'ABC123', pairUrl: 'https://box.tailnet.ts.net/#pair=ABC123', qrSvg: svg, expiresAt },
  });

  assert.equal(nodes.get('mobileStatusPill').textContent, 'Tailscale');
  assert.ok(nodes.get('mobileStatusPill').classList.contains('is-on'));
  assert.equal(nodes.get('mobileEnableSwitch').getAttribute('aria-checked'), 'true');
  assert.equal(nodes.get('mobileModeTailscale').checked, true);
  assert.equal(nodes.get('mobileModeTailscale').disabled, false);
  assert.equal(nodes.get('mobileModeLan').checked, false);
  assert.equal(nodes.get('mobileModeLan').disabled, false);
  assert.match(nodes.get('mobileHint').textContent, /box\.tailnet\.ts\.net/);
  assert.match(nodes.get('mobileInstallTip').textContent, /Add to Home Screen/);
  assert.equal(nodes.get('mobileQrCard').hidden, false);
  assert.equal(nodes.get('mobileQrBox').textContent, svg);
  assert.equal(nodes.get('mobilePairCode').textContent, 'ABC123');
  assert.equal(nodes.get('mobileUrlText').textContent, 'https://box.tailnet.ts.net');
  assert.match(nodes.get('mobileExpiry').textContent, /^Expires /);
});

test('renderMobileModal shows LAN/off state and clears pairing card when absent', () => {
  const nodes = installMobileDom();
  app.renderMobileModal({
    enabled: false,
    mode: 'off',
    url: '',
    error: '',
    tailscale: { installed: false, running: false, dnsName: '', error: 'tailscale missing' },
    lan: { available: false, ip: '' },
    pairing: null,
  });

  assert.equal(nodes.get('mobileStatusPill').textContent, 'Off');
  assert.ok(nodes.get('mobileStatusPill').classList.contains('is-off'));
  assert.equal(nodes.get('mobileEnableSwitch').getAttribute('aria-checked'), 'false');
  assert.equal(nodes.get('mobileModeTailscale').disabled, true);
  assert.equal(nodes.get('mobileModeLan').disabled, true);
  assert.equal(nodes.get('mobileHint').textContent, 'Mobile access is off.');
  assert.equal(nodes.get('mobileInstallTip').textContent, 'Enable mobile access to pair your phone.');
  assert.equal(nodes.get('mobileQrCard').hidden, true);
  assert.equal(nodes.get('mobileQrBox').textContent, '');
  assert.equal(nodes.get('mobilePairCode').textContent, '');
  assert.equal(nodes.get('mobileExpiry').textContent, '');

  app.renderMobileModal({
    enabled: true,
    mode: 'lan',
    url: 'http://192.168.1.20:8080',
    error: '',
    tailscale: { installed: true, running: false, dnsName: '', error: '' },
    lan: { available: true, ip: '192.168.1.20' },
    pairing: null,
  });

  assert.equal(nodes.get('mobileStatusPill').textContent, 'LAN');
  assert.equal(nodes.get('mobileModeLan').checked, true);
  assert.equal(nodes.get('mobileUrlText').textContent, 'http://192.168.1.20:8080');
  assert.match(nodes.get('mobileHint').textContent, /192\.168\.1\.20/);
  assert.match(nodes.get('mobileInstallTip').textContent, /open in the browser/);
  assert.match(nodes.get('mobileInstallTip').textContent, /For an installable app, use Tailscale mode\./);
  assert.doesNotMatch(nodes.get('mobileInstallTip').textContent, /Add to Home Screen/);
});

test('renderMobileModal renders the pairing code for the current pairing', () => {
  const nodes = installMobileDom();
  app.renderMobileModal({
    enabled: true,
    mode: 'lan',
    url: 'http://192.168.1.20:7337',
    pairing: {
      code: 'AbCdEfGhIjKlMnOpQrStUv',
      pairUrl: 'http://192.168.1.20:7337/#pair=AbCdEfGhIjKlMnOpQrStUv',
      qrSvg: '<svg/>',
    },
  });
  assert.equal(nodes.get('mobilePairCode').textContent, 'AbCdEfGhIjKlMnOpQrStUv');

  app.renderMobileModal({
    enabled: true,
    mode: 'lan',
    url: 'http://192.168.1.20:7337',
    pairing: null,
  });
  assert.equal(nodes.get('mobilePairCode').textContent, '');
});

test('refreshMobileStatus exchanges a pairing code entered in the 401 prompt', async () => {
  resetLocation();
  app.window.prompt = () => 'pair-code-xyz';
  const calls = [];
  const status = { enabled: true, mode: 'lan', url: 'http://192.168.1.20:7337', pairing: null };
  app.setFetch(async (path, init = {}) => {
    calls.push({ path, init });
    if (path === '/api/mobile/pair/exchange') {
      return new Response(JSON.stringify({ token: 'tok-paired' }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    }
    if (init.headers?.Authorization === 'Bearer tok-paired') {
      return new Response(JSON.stringify(status), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    }
    return new Response(JSON.stringify({ error: 'unauthorized' }), {
      status: 401,
      headers: { 'content-type': 'application/json' },
    });
  });

  const result = await app.refreshMobileStatus();

  assert.equal(result.mode, 'lan');
  assert.equal(app.state.token, 'tok-paired');
  assert.equal(app.localStorage.getItem('ramen.token'), 'tok-paired');
  const exchange = calls.find((call) => call.path === '/api/mobile/pair/exchange');
  assert.ok(exchange);
  assert.equal(exchange.init.method, 'POST');
  assert.equal(exchange.init.body, JSON.stringify({ code: 'pair-code-xyz' }));
  const last = calls[calls.length - 1];
  assert.equal(last.path, '/api/mobile/status');
  assert.equal(last.init.headers.Authorization, 'Bearer tok-paired');
});

test('refreshMobileStatus falls back to treating prompt input as a raw token', async () => {
  resetLocation();
  app.window.prompt = () => 'raw-api-token';
  const calls = [];
  const status = { enabled: false, mode: 'off', url: '', pairing: null };
  app.setFetch(async (path, init = {}) => {
    calls.push({ path, init });
    if (path === '/api/mobile/pair/exchange') {
      return new Response(JSON.stringify({ error: 'invalid or expired pairing code' }), {
        status: 401,
        headers: { 'content-type': 'application/json' },
      });
    }
    if (init.headers?.Authorization === 'Bearer raw-api-token') {
      return new Response(JSON.stringify(status), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    }
    return new Response(JSON.stringify({ error: 'unauthorized' }), {
      status: 401,
      headers: { 'content-type': 'application/json' },
    });
  });

  const result = await app.refreshMobileStatus();

  assert.equal(result.mode, 'off');
  assert.equal(app.state.token, 'raw-api-token');
  assert.equal(app.localStorage.getItem('ramen.token'), 'raw-api-token');
  assert.equal(calls.filter((call) => call.path === '/api/mobile/pair/exchange').length, 1);
  const last = calls[calls.length - 1];
  assert.equal(last.path, '/api/mobile/status');
  assert.equal(last.init.headers.Authorization, 'Bearer raw-api-token');
});

test('renderMobileModal surfaces status and Tailscale errors in the hint', () => {
  const nodes = installMobileDom();

  app.renderMobileModal({
    enabled: true,
    mode: 'tailscale',
    url: '',
    error: 'port already in use',
    tailscale: { installed: true, running: true, dnsName: '', error: '' },
    lan: { available: true, ip: '10.0.0.2' },
    pairing: null,
  });
  assert.equal(nodes.get('mobileHint').textContent, 'port already in use');
  assert.ok(nodes.get('mobileHint').classList.contains('is-error'));
  assert.ok(nodes.get('mobileStatusPill').classList.contains('is-error'));

  app.renderMobileModal({
    enabled: true,
    mode: 'tailscale',
    url: '',
    error: '',
    tailscale: { installed: true, running: false, dnsName: '', error: '' },
    lan: { available: true, ip: '10.0.0.2' },
    pairing: null,
  });
  assert.match(nodes.get('mobileHint').textContent, /not connected/i);
  assert.equal(nodes.get('mobileModeTailscale').disabled, true);
});

test('getMobileCopyUrl prefers active pairing link and falls back to base url', () => {
  installMobileDom();
  app.renderMobileModal({
    enabled: true,
    mode: 'tailscale',
    url: 'https://box.tailnet.ts.net',
    pairing: { code: 'XYZ', pairUrl: 'https://box.tailnet.ts.net/#pair=XYZ', qrSvg: '<svg/>' },
  });
  assert.equal(app.getMobileCopyUrl(), 'https://box.tailnet.ts.net/#pair=XYZ');

  app.renderMobileModal({
    enabled: true,
    mode: 'lan',
    url: 'http://192.168.1.20:7337',
    pairing: null,
  });
  assert.equal(app.getMobileCopyUrl(), 'http://192.168.1.20:7337');
});
