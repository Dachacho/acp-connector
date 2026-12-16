/* acp-connector web UI — drawers module. Native ES module, zero build step. */
import { PROVIDER_ORDER, basename, bucketTotal, clampPercent, dom, el, formatCompact, formatCost, loadingNote, providerLabel, safeHttpUrl, state, toast, runtime } from './state.js';
import { api } from './api.js';
import { effectiveQuotaWindow, formatQuotaAge, formatResetCountdown, normalizeUsageBucket, normalizeUsageSummary, quotaMeterState, sumUsageBuckets, usageWarning } from './usage.js';
import { highlightCode } from './markdown.js';
import { closeSidebar } from './sidebar.js';
import { closeModelPicker } from './model-picker.js';
import { closeSlashPop } from './commands.js';

const DIFF_LINE_RE = /[^\n]+/g;
const TRAILING_CR_RE = /\r$/;
const NOT_GIT_REPO_RE = /not a git repository/i;

/* ----------------------------------------------------------- code viewer */

export const MAX_CODE_TABS = 12;

export const codeViewer = {
  tabs: [], /* [{ path, name, lang, line, endLine, content, truncated, binary, isDir, entries, size }] */
  activePath: '',
  wrapped: false,
  timer: null,
  loadSeq: 0, /* monotonic token so stale openCodeTarget results are ignored */
};

export function applyCodeWrap() {
  const wrapped = Boolean(codeViewer.wrapped);
  dom.codeBody?.classList.toggle('is-wrapped', wrapped);
  if (dom.wrapCodeBtn) {
    dom.wrapCodeBtn.classList.toggle('is-active', wrapped);
    dom.wrapCodeBtn.setAttribute('aria-pressed', String(wrapped));
  }
}

export function toggleCodeWrap(force) {
  codeViewer.wrapped = force === undefined ? !codeViewer.wrapped : Boolean(force);
  applyCodeWrap();
}

export function showCodeDrawer() {
  closeUsageDrawer(true);
  clearTimeout(codeViewer.timer);
  dom.codeDrawer.hidden = false;
  dom.drawerBackdrop.hidden = false;
  dom.codeDrawer.setAttribute('aria-hidden', 'false');
  requestAnimationFrame(() => {
    dom.drawerBackdrop.classList.add('is-open');
    dom.codeDrawer.classList.add('is-open');
  });
}

export function closeCodeViewer(keepBackdrop = false) {
  if (!dom.codeDrawer || dom.codeDrawer.hidden) return;
  codeViewer.loadSeq += 1; /* invalidate any in-flight openCodeTarget */
  dom.codeDrawer.classList.remove('is-open');
  if (!keepBackdrop) dom.drawerBackdrop.classList.remove('is-open');
  dom.codeDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(codeViewer.timer);
  /* Release the large source strings as soon as the drawer closes; tab
     metadata/paths stay so reopening can refetch in place. */
  for (const tab of codeViewer.tabs) {
    tab.content = '';
    tab.entries = [];
    tab.unloaded = true;
  }
  codeViewer.timer = setTimeout(() => {
    dom.codeDrawer.hidden = true;
    dom.codeBody.replaceChildren(); /* release large highlighted DOM once hidden */
    if (!keepBackdrop && dom.usageDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}

/* Drop viewer tabs and release their DOM when the active thread/project changes. */
export function resetCodeViewer() {
  if (dom.diffDrawer?.open) dom.diffDrawer.close();
  codeViewer.tabs = [];
  codeViewer.activePath = '';
  codeViewer.loadSeq += 1; /* a response for the old context must not land here */
  closeCodeViewer();
}

export function activeCodeTab() {
  return codeViewer.tabs.find((t) => t.path === codeViewer.activePath) || null;
}

function activateCodeTab(tab) {
  if (tab.unloaded) {
    const target = tab.line > 0
      ? (tab.endLine > tab.line ? `${tab.path}:${tab.line}-${tab.endLine}` : `${tab.path}:${tab.line}`)
      : tab.path;
    openCodeTarget(target);
    return;
  }
  codeViewer.activePath = tab.path;
  renderCodeViewer();
}

export function renderCodeTabs() {
  const frag = document.createDocumentFragment();
  for (const tab of codeViewer.tabs) {
    const btn = el('div', 'code-tab');
    btn.setAttribute('role', 'tab');
    btn.tabIndex = 0;
    const isActive = tab.path === codeViewer.activePath;
    if (isActive) btn.classList.add('is-active');
    btn.setAttribute('aria-selected', String(isActive));
    btn.title = tab.path;

    btn.appendChild(el('span', 'code-tab-name', tab.name || tab.path));
    if (tab.line > 0) {
      const range = tab.endLine > tab.line ? `L${tab.line}-${tab.endLine}` : `L${tab.line}`;
      btn.appendChild(el('span', 'code-tab-line', range));
    }
    const closeBtn = el('button', 'code-tab-close', '×');
    closeBtn.type = 'button';
    closeBtn.title = `Close ${tab.name}`;
    closeBtn.setAttribute('aria-label', `Close ${tab.name}`);
    closeBtn.addEventListener('click', (event) => {
      event.stopPropagation();
      closeCodeTab(tab.path);
    });
    btn.appendChild(closeBtn);

    btn.addEventListener('click', () => activateCodeTab(tab));
    btn.addEventListener('keydown', (event) => {
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        activateCodeTab(tab);
      }
    });
    frag.appendChild(btn);
  }
  dom.codeTabs.replaceChildren(frag);
}

export function closeCodeTab(path) {
  const idx = codeViewer.tabs.findIndex((t) => t.path === path);
  if (idx < 0) return;
  codeViewer.tabs.splice(idx, 1);
  if (!codeViewer.tabs.length) {
    codeViewer.activePath = '';
    closeCodeViewer();
    return;
  }
  if (codeViewer.activePath === path) {
    codeViewer.activePath = '';
    const next = codeViewer.tabs[Math.min(idx, codeViewer.tabs.length - 1)];
    activateCodeTab(next);
    return;
  }
  renderCodeViewer();
}

/* Syntax highlighting is linear but still builds a span per token, so large
   inputs render as plain text to keep the tab responsive and under budget. */
export function shouldHighlightLine(contentLength, lineLength) {
  return contentLength <= 50000 && lineLength <= 2000;
}

/* Token spans may contain newlines (block comments, template literals). Split
   the single highlight pass into per-line fragments while keeping each token's
   class continuous across the line break. */
function splitHighlightedCodeLines(fragment, lineCount) {
  const lines = Array.from({ length: Math.max(1, lineCount) }, () => document.createDocumentFragment());
  let lineIndex = 0;
  for (const node of [...(fragment.childNodes || [])]) {
    const isElement = Boolean(node.tagName && node.className);
    const parts = String(node.textContent || '').split('\n');
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      if (part) {
        const target = lines[Math.min(lineIndex, lines.length - 1)];
        if (isElement) target.appendChild(el(node.tagName.toLowerCase(), node.className, part));
        else target.appendChild(document.createTextNode(part));
      }
      if (i < parts.length - 1) lineIndex++;
    }
  }
  return lines;
}

function viewerPath(path, cwd = '') {
  // macOS resolves /var and /tmp through /private in file responses.
  const normalize = value => value.replace(/^\/private(?=\/(?:var|tmp)\/)/, '');
  const root = normalize(cwd || '').replace(/\/+$/, '');
  const file = normalize(path);
  if (root && file.startsWith(root + '/')) return file.slice(root.length + 1);
  const parts = path.split('/');
  return path.startsWith('/') && parts.length > 4 ? '…/' + parts.slice(-3).join('/') : path;
}

export function renderCodeViewer() {
  renderCodeTabs();
  const tab = activeCodeTab();
  if (!tab) return;

  dom.codeFileName.textContent = tab.name || 'File';
  const displayPath = viewerPath(tab.path, state.currentThread?.cwd);
  dom.codeFilePath.textContent = tab.line > 0
    ? `${displayPath}:${tab.line}${tab.endLine > tab.line ? `-${tab.endLine}` : ''}`
    : displayPath;
  dom.codeFilePath.title = tab.path;
  const hideTextActions = Boolean(tab.isDir || tab.binary || !tab.content);
  dom.copyCodeBtn.hidden = hideTextActions;
  if (dom.wrapCodeBtn) dom.wrapCodeBtn.hidden = hideTextActions;
  applyCodeWrap();

  const frag = document.createDocumentFragment();
  if (tab.isDir) {
    if (tab.truncated) {
      frag.appendChild(el('div', 'code-banner', 'Showing first 200 directory entries.'));
    }
    const list = el('ul', 'code-dir-list');
    const listFragment = document.createDocumentFragment();
    const sorted = [...(tab.entries || [])].sort((a, b) => {
      if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
      return a.name.localeCompare(b.name);
    });
    for (const entry of sorted) {
      const li = el('li');
      const item = el('button', 'code-dir-item');
      item.type = 'button';
      item.appendChild(el('span', '', entry.isDir ? `${entry.name}/` : entry.name));
      item.appendChild(el('span', 'dir-tag', entry.isDir ? 'dir' : 'file'));
      item.addEventListener('click', () => openCodeTarget(entry.path));
      li.appendChild(item);
      listFragment.appendChild(li);
    }
    if (!sorted.length) {
      listFragment.appendChild(el('li', 'diff-empty', 'Directory is empty.'));
    }
    list.appendChild(listFragment);
    frag.appendChild(list);
    dom.codeBody.replaceChildren(frag);
    return;
  }

  if (tab.binary) {
    const box = el('div', 'diff-empty');
    box.appendChild(el('span', 'big', 'BIN'));
    box.appendChild(document.createTextNode(`Binary file (${tab.size || 0} bytes). Use "Open in Editor" to inspect it externally.`));
    frag.appendChild(box);
    dom.codeBody.replaceChildren(frag);
    return;
  }

  if (tab.truncated) {
    frag.appendChild(el('div', 'code-banner', 'Large file truncated at 512 KB for preview. Use "Open in Editor" for the full file.'));
  }

  const content = String(tab.content || '');
  const contentLength = content.length;
  const lines = content.split('\n');
  let maxLineLength = 0;
  for (const line of lines) {
    if (line.length > maxLineLength) maxLineLength = line.length;
  }
  const highlightedLines = contentLength > 0 && shouldHighlightLine(contentLength, maxLineLength)
    ? splitHighlightedCodeLines(highlightCode(content, tab.lang || ''), lines.length)
    : null;
  const startLine = tab.line > 0 ? tab.line : 0;
  const endLine = tab.endLine >= startLine && startLine > 0 ? tab.endLine : startLine;

  const table = el('table', 'code-table');
  const tbody = el('tbody');
  const rowsFragment = document.createDocumentFragment();
  let targetRow = null;
  for (let i = 0; i < lines.length; i++) {
    const ln = i + 1;
    const tr = el('tr', 'code-row');
    if (startLine > 0 && ln >= startLine && ln <= endLine) {
      tr.classList.add('is-hl');
      if (ln === startLine) targetRow = tr;
    }
    const tdLn = el('td', 'code-ln', String(ln));
    const tdSrc = el('td', 'code-src');
    if (lines[i].length) {
      const lineFragment = highlightedLines ? highlightedLines[i] : null;
      if (lineFragment && lineFragment.childNodes.length) tdSrc.appendChild(lineFragment);
      else tdSrc.textContent = lines[i];
    } else {
      tdSrc.textContent = ' ';
    }
    tr.append(tdLn, tdSrc);
    rowsFragment.appendChild(tr);
  }
  tbody.appendChild(rowsFragment);
  table.appendChild(tbody);
  frag.appendChild(table);
  dom.codeBody.replaceChildren(frag);

  if (targetRow) {
    requestAnimationFrame(() => targetRow.scrollIntoView({ block: 'center' }));
  } else {
    dom.codeBody.scrollTop = 0;
  }
}

export async function openCodeTarget(target) {
  if (!target) return;
  showCodeDrawer();
  const seq = ++codeViewer.loadSeq;
  dom.codeFileName.textContent = 'Loading…';
  dom.codeFilePath.textContent = target;
  dom.codeBody.replaceChildren(el('div', 'diff-empty', 'Loading file…'));

  try {
    const qs = new URLSearchParams({ target, cwd: state.currentThread?.cwd || '' });
    const data = await api(`/api/file?${qs.toString()}`);
    if (seq !== codeViewer.loadSeq) return; /* a newer open superseded this one */
    const entry = {
      path: data.path,
      name: data.name || data.path.split('/').pop(),
      lang: data.lang || '',
      line: data.line || 0,
      endLine: data.endLine || 0,
      content: data.content || '',
      truncated: Boolean(data.truncated),
      binary: Boolean(data.binary),
      isDir: Boolean(data.isDir),
      entries: data.entries || [],
      size: data.size || 0,
    };
    const existingIdx = codeViewer.tabs.findIndex((t) => t.path === entry.path);
    if (existingIdx >= 0) {
      codeViewer.tabs[existingIdx] = entry;
    } else {
      codeViewer.tabs.push(entry);
      if (codeViewer.tabs.length > MAX_CODE_TABS) codeViewer.tabs.shift();
    }
    codeViewer.activePath = entry.path;
    renderCodeViewer();
  } catch (err) {
    if (seq !== codeViewer.loadSeq) return; /* stale error: never clobber a newer open */
    const current = activeCodeTab();
    if (current && !current.unloaded) {
      /* Restore the active loaded tab so a failure never leaves "Loading…" behind. */
      renderCodeViewer();
    } else {
      dom.codeFileName.textContent = basename(target);
      dom.codeFilePath.textContent = target;
      const box = el('div', 'diff-empty');
      box.appendChild(el('span', 'big', '!'));
      box.appendChild(document.createTextNode(err.message || `Could not load ${target}`));
      dom.codeBody.replaceChildren(box);
    }
    toast(err.message || `Could not open ${target}`, 'error');
  }
}

/* ------------------------------------------------------ usage & context meter */

function bucketTooltip(bucket) {
  const data = bucket || normalizeUsageBucket({});
  return [
    `${data.turns} turn${data.turns === 1 ? '' : 's'}`,
    `in ${formatCompact(data.inputTokens)}`,
    `out ${formatCompact(data.outputTokens)}`,
  ].join(' · ');
}

const expandedProviders = new Set();

function buildUsageToday(summary) {
  const total = sumUsageBuckets(PROVIDER_ORDER.map(name => summary?.providers?.[name]?.today));
  const strip = el('section', 'usage-today');
  strip.appendChild(el('h3', '', 'Today'));
  for (const [label, value] of [['Tokens', formatCompact(total.totalTokens)], ['Turns', formatCompact(total.turns)]]) {
    const metric = el('div');
    metric.append(el('strong', '', value), el('span', '', label));
    strip.appendChild(metric);
  }
  return strip;
}

export function buildUsageOverviewSection(summary) {
  const periods = [['today', 'Today'], ['week', '7 days'], ['allTime', 'All time']];
  const table = el('table', 'usage-table');
  table.appendChild(el('caption', '', 'Token usage'));
  const head = el('thead');
  const headers = el('tr');
  headers.appendChild(el('th', '', 'Provider'));
  for (const [, label] of periods) headers.appendChild(el('th', '', label));
  head.appendChild(headers);
  table.appendChild(head);

  function addRow(parent, label, buckets, format) {
    const row = el('tr');
    const title = el('th');
    title.append(label);
    title.scope = 'row';
    row.appendChild(title);
    for (const bucket of buckets) {
      const cell = el('td', '', format(bucket));
      cell.title = bucketTooltip(bucket);
      row.appendChild(cell);
    }
    parent.appendChild(row);
    return row;
  }

  const body = el('tbody');
  const tokens = (bucket) => formatCompact(bucketTotal(bucket));
  for (const name of PROVIDER_ORDER) {
    if (summary?.providers?.[name]?.present === false) continue;
    const buckets = periods.map(([key]) => summary?.providers?.[name]?.[key] || normalizeUsageBucket({}));
    const toggle = el('button', 'usage-toggle', providerLabel(name));
    toggle.type = 'button';
    toggle.dataset.provider = name;
    addRow(body, toggle, buckets, tokens);
    const rows = [];
    for (const [label, key] of [
      ['Input', 'inputTokens'], ['Output', 'outputTokens'], ['Cache read', 'cachedReadTokens'],
      ['Cache write', 'cachedWriteTokens'], ['Reasoning', 'thoughtTokens'], ['Turns', 'turns'],
    ]) {
      if (!buckets.some(bucket => bucket[key]) && !['inputTokens', 'outputTokens', 'turns'].includes(key)) continue;
      const row = addRow(body, label, buckets, bucket => formatCompact(bucket[key]));
      row.className = 'usage-detail';
      rows.push(row);
    }
    function syncExpanded() {
      const open = expandedProviders.has(name);
      toggle.setAttribute('aria-expanded', String(open));
      for (const row of rows) row.hidden = !open;
    }
    toggle.addEventListener('click', () => {
      if (expandedProviders.has(name)) expandedProviders.delete(name);
      else expandedProviders.add(name);
      syncExpanded();
    });
    syncExpanded();
  }
  const totals = periods.map(([key]) =>
    sumUsageBuckets(PROVIDER_ORDER.map((name) => summary?.providers?.[name]?.[key])));
  const foot = el('tfoot');
  addRow(foot, 'Total tokens', totals, tokens);
  addRow(foot, 'Turns', totals, (bucket) => formatCompact(bucket.turns));
  table.append(body, foot);
  return table;
}

function appendReset(parent, resetsAt) {
  if (!resetsAt) return;
  const reset = el('time', 'usage-quota-reset', formatResetCountdown(resetsAt));
  reset.dataset.reset = String(resetsAt);
  reset.title = new Date(resetsAt).toLocaleString();
  parent.appendChild(reset);
}

function appendQuotaAge(parent, fetchedAt) {
  const age = el('span', 'usage-quota-age', formatQuotaAge(fetchedAt));
  age.dataset.fetched = String(Number(fetchedAt) || 0);
  age.hidden = !age.textContent;
  if (fetchedAt) age.title = `Last fetched ${new Date(fetchedAt).toLocaleString()}`;
  parent.appendChild(age);
}

export function buildUsageQuotaBlock(quota, name, tier) {
  const wrap = el('section', 'usage-quota');
  const head = el('div', 'usage-quota-head');
  const title = name ? providerLabel(name) : 'Subscription quota';
  head.appendChild(el('h3', '', title));
  const plans = new Set([quota.plan, tier?.name]);
  for (const plan of plans) {
    if (plan && plan !== title) head.appendChild(el('span', 'usage-quota-plan', plan));
  }
  appendQuotaAge(head, quota.fetchedAt);
  wrap.appendChild(head);

  if (quota.windows?.length) {
    const list = el('div', 'usage-quota-windows');
    for (const raw of quota.windows) {
      const window = effectiveQuotaWindow(raw);
      const row = el('div', 'usage-quota-window');
      if (window.rolledOver) row.classList.add('is-rolled-over');
      const top = el('div', 'usage-goal-head');
      const label = el('span', 'usage-goal-label');
      label.appendChild(document.createTextNode(window.label));
      if (window.rolledOver) label.appendChild(el('span', 'usage-quota-reset', 'reset since last check'));
      else appendReset(label, window.resetsAt);
      top.appendChild(label);
      const pct = window.limited ? 0 : Math.round(clampPercent(window.remainingPercent));
      const val = el('span', 'usage-goal-value', window.limited ? 'limit reached' : `${pct}% remaining`);
      const meterState = quotaMeterState(window);
      if (meterState) val.classList.add(`is-${meterState}`);
      top.appendChild(val);
      row.appendChild(top);

      const bar = el('div', 'usage-bar');
      bar.setAttribute('role', 'progressbar');
      bar.setAttribute('aria-label', `${window.label} quota remaining`);
      bar.setAttribute('aria-valuemin', '0');
      bar.setAttribute('aria-valuemax', '100');
      bar.setAttribute('aria-valuenow', String(pct));
      const fill = el('span', 'usage-fill');
      fill.style.width = `${pct}%`;
      if (meterState) fill.classList.add(`is-${meterState}`);
      bar.appendChild(fill);
      row.appendChild(bar);

      list.appendChild(row);
    }
    wrap.appendChild(list);
  }

  if (quota.budgets?.length) {
    const list = el('div', 'usage-quota-budgets');
    for (const budget of quota.budgets) {
      const row = el('div', 'usage-quota-budget');
      row.appendChild(el('span', 'usage-goal-label', budget.id ? `Budget ${budget.id}` : 'Budget'));
      const value = el('span', 'usage-goal-value',
        `${formatCost(budget.spentUsd)} / ${formatCost(budget.limitUsd)}`);
      value.title = `$${budget.spentUsd.toFixed(2)} of $${budget.limitUsd.toFixed(2)}`;
      row.appendChild(value);
      appendReset(row, budget.resetsAt);
      list.appendChild(row);
    }
    wrap.appendChild(list);
  }

  const linkUrl = safeHttpUrl(quota.usageUrl);
  if (linkUrl) {
    const link = el('a', 'usage-quota-link',
      quota.source === 'tier' ? 'Upgrade plan ↗' : 'Open usage console ↗');
    link.href = linkUrl;
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    head.appendChild(link);
  }
  return wrap;
}

export function buildUsageQuotasSection(summary) {
  const section = el('div', 'usage-quotas');
  for (const name of PROVIDER_ORDER) {
    const { quota, tier } = summary.providers[name] || {};
    if (!quota && !tier?.name) continue;
    section.appendChild(buildUsageQuotaBlock(quota || {}, name, tier));
  }
  return section.children.length ? section : null;
}

export function renderUsageDrawer() {
  const body = dom.usageBody;
  if (!body) return;
  const summary = state.usageSummary;
  if (!summary) {
    body.replaceChildren(loadingNote('Loading usage…'));
    return;
  }

  const fragment = document.createDocumentFragment();
  const quotas = buildUsageQuotasSection(summary);
  fragment.appendChild(buildUsageToday(summary));
  if (quotas) fragment.append(el('h2', 'usage-limits-title', 'Limits'), quotas);
  fragment.appendChild(buildUsageOverviewSection(summary));
  const focused = document.activeElement?.classList.contains('usage-toggle')
    && document.activeElement.getAttribute('data-provider');
  body.replaceChildren(fragment);
  if (PROVIDER_ORDER.includes(focused)) {
    body.querySelector(`button[data-provider="${focused}"]`)?.focus({ preventScroll: true });
  }
}

let usageRequest;
let usageDrawerFrame = 0;
let lastUpdated = 0;
let usageClock;
let warningTimer;
let returnFocus;

function renderUsageWarning() {
  const badge = dom.usageWarning;
  if (!badge) return;
  clearTimeout(warningTimer);
  const warning = usageWarning(state.usageSummary);
  badge.hidden = !warning;
  if (!warning) return;
  const { name, window, remaining } = warning;
  badge.textContent = `${providerLabel(name)} ${Math.round(remaining)}% left`;
  badge.title = `${providerLabel(name)} · ${window.label}`;
  if (window.resetsAt) {
    badge.title += ` · Resets ${new Date(window.resetsAt).toLocaleString()}`;
    // A monthly reset can exceed the maximum delay supported by setTimeout.
    warningTimer = setTimeout(renderUsageWarning, Math.min(window.resetsAt - Date.now(), 2147483647));
  }
  badge.classList.toggle('is-danger', quotaMeterState(window) === 'danger');
}

function updateUsageClock() {
  if (lastUpdated && !usageRequest) {
    const minutes = Math.floor((Date.now() - lastUpdated) / 60000);
    dom.usageUpdated.textContent = minutes ? `Updated ${minutes}m ago` : 'Updated just now';
  }
  let rolledOver = false;
  for (const reset of dom.usageBody.querySelectorAll('.usage-quota-reset[data-reset]')) {
    if (Number(reset.dataset.reset) <= Date.now()) rolledOver = true;
    reset.textContent = formatResetCountdown(reset.dataset.reset);
  }
  for (const age of dom.usageBody.querySelectorAll('.usage-quota-age')) {
    age.textContent = formatQuotaAge(age.dataset.fetched);
    age.hidden = !age.textContent;
  }
  // A window crossed its reset while the drawer was open: redraw its meter.
  if (rolledOver && dom.usageDrawer.getAttribute('aria-hidden') === 'false') renderUsageDrawer();
}

export function loadUsage({ refresh = false } = {}) {
  if (usageRequest) return usageRequest;
  dom.refreshUsageBtn.disabled = true;
  dom.usageUpdated.textContent = 'Refreshing…';
  usageRequest = api(refresh ? '/api/usage?refresh=1' : '/api/usage').then(raw => {
    state.usageSummary = normalizeUsageSummary(raw);
    lastUpdated = Date.now();
    renderUsageWarning();
    if (dom.usageDrawer.getAttribute('aria-hidden') === 'false') renderUsageDrawer();
    dom.usageUpdated.textContent = 'Updated just now';
  }).catch(err => {
    lastUpdated = 0;
    dom.usageUpdated.textContent = state.usageSummary ? 'Refresh failed · Showing saved data' : 'Refresh failed';
    if (!state.usageSummary && !dom.usageDrawer.hidden) {
      dom.usageBody.replaceChildren(el('div', 'diff-empty', err.message || 'Could not load usage.'));
    }
  }).finally(() => {
    usageRequest = null;
    dom.refreshUsageBtn.disabled = false;
  });
  return usageRequest;
}

export function scheduleUsageRefresh() {
  clearTimeout(runtime.usageRefreshTimer);
  runtime.usageRefreshTimer = setTimeout(() => {
    runtime.usageRefreshTimer = 0;
    // An in-flight snapshot may predate the turn that just finished.
    if (usageRequest) usageRequest.then(scheduleUsageRefresh);
    else loadUsage();
  }, 1200);
}

export function openUsageDrawer() {
  if (!dom.usageDrawer) return;
  returnFocus = dom.sidebar.classList.contains('is-open') ? dom.menuBtn : document.activeElement;
  closeSidebar();
  closeModelPicker();
  closeSlashPop();
  closeCodeViewer(true);
  clearTimeout(runtime.usageTimer);
  dom.app.inert = true;
  dom.usageDrawer.hidden = false;
  dom.drawerBackdrop.hidden = false;
  dom.usageDrawer.setAttribute('aria-hidden', 'false');
  cancelAnimationFrame(usageDrawerFrame);
  usageDrawerFrame = requestAnimationFrame(() => {
    usageDrawerFrame = 0;
    if (dom.usageDrawer.getAttribute('aria-hidden') !== 'false') return;
    dom.drawerBackdrop.classList.add('is-open');
    dom.usageDrawer.classList.add('is-open');
    dom.closeUsageBtn.focus();
  });
  renderUsageDrawer();
  updateUsageClock();
  clearInterval(usageClock);
  usageClock = setInterval(updateUsageClock, 30000);
  if (Date.now() - lastUpdated > 30000) loadUsage({ refresh: true });
}

export function closeUsageDrawer(keepBackdrop = false) {
  if (!dom.usageDrawer || dom.usageDrawer.hidden) return;
  cancelAnimationFrame(usageDrawerFrame);
  usageDrawerFrame = 0;
  clearInterval(usageClock);
  dom.app.inert = false;
  if (!keepBackdrop) returnFocus?.focus?.({ preventScroll: true });
  returnFocus = null;
  dom.usageDrawer.classList.remove('is-open');
  if (!keepBackdrop) dom.drawerBackdrop.classList.remove('is-open');
  dom.usageDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(runtime.usageTimer);
  runtime.usageTimer = setTimeout(() => {
    dom.usageDrawer.hidden = true;
    if (!keepBackdrop && dom.codeDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}

/* ----------------------------------------------------------- Git changes */

function diffCounts(node, added, deleted) {
  node.append(el('span', 'diff-add', '+' + added), el('span', 'diff-del', '−' + deleted));
}

let badgeRequest = 0;

export function setDiffBadge(added = 0, deleted = 0, truncated = false) {
  if (!dom.diffBadge) return;
  const visible = !truncated && (added > 0 || deleted > 0);
  dom.diffBadge.hidden = !visible;
  dom.diffBadge.replaceChildren();
  if (visible) diffCounts(dom.diffBadge, added, deleted);
  const label = visible ? `Git changes, ${added} additions, ${deleted} deletions` : 'Git changes';
  dom.diffBtn.title = label;
  dom.diffBtn.setAttribute('aria-label', label);
}

export async function refreshDiffBadge(reset = false) {
  const id = state.currentThreadId;
  if (!id || !dom.diffBadge) return;
  const request = ++badgeRequest;
  if (reset) setDiffBadge();
  try {
    const stats = await api('/api/threads/' + encodeURIComponent(id) + '/diff?view=summary');
    if (request === badgeRequest && id === state.currentThreadId) {
      setDiffBadge(stats.added, stats.deleted, stats.truncated);
    }
  } catch {
    if (request === badgeRequest && id === state.currentThreadId) setDiffBadge();
  }
}

function diffPatch(patch) {
  const pre = el('pre', 'diff-patch');
  pre.tabIndex = 0;
  let inHunk = false;
  let count = 0;
  const fragment = document.createDocumentFragment();
  for (const [line] of patch.matchAll(DIFF_LINE_RE)) {
    if (++count > 2000) {
      fragment.appendChild(el('span', 'diff-note', 'Preview limited to 2,000 lines.'));
      break;
    }
    const hunk = line.startsWith('@@');
    if (hunk) inHunk = true;
    const kind = !inHunk ? 'diff-meta' : hunk ? 'diff-hunk' : line.startsWith('+') ? 'diff-add'
      : line.startsWith('-') ? 'diff-del' : '';
    fragment.appendChild(el('span', kind, line.replace(TRAILING_CR_RE, '')));
  }
  pre.appendChild(fragment);
  return pre;
}

export function renderDiff({ files, truncated }) {
  const body = dom.diffBody;
  let added = 0;
  let deleted = 0;
  const fragment = document.createDocumentFragment();
  if (truncated) fragment.appendChild(el('div', 'diff-note', 'Large change set. File list, totals or patches may be incomplete.'));
  if (!files.length && !truncated) {
    fragment.appendChild(el('div', 'diff-empty',
      state.currentThread?.worktreeBranch ? 'No changes on this branch yet.' : 'Working tree clean.'));
  }
  for (const file of files) {
    added += file.added;
    deleted += file.deleted;
    const expandable = file.patch && !file.binary;
    const row = el(expandable ? 'details' : 'div', 'diff-file');
    const header = el(expandable ? 'summary' : 'div', 'diff-row');
    const path = file.previous ? file.previous + ' → ' + file.path : file.path;
    header.append(el('span', 'diff-path', path));
    if (file.untracked) header.append(el('span', 'diff-tag', 'Untracked'));
    if (file.binary) {
      header.append(el('span', 'diff-tag', 'Binary'));
    } else if (!file.untracked || file.added) {
      diffCounts(header, file.added, file.deleted);
    }
    row.append(header);
    if (expandable) {
      row.name = 'git-patches';
      row.open = files.length === 1 && !truncated && file.patch.length <= 16384 && file.added + file.deleted <= 100;
      row.addEventListener('toggle', () => {
        row.children[1]?.remove();
        if (row.open) row.append(diffPatch(file.patch));
      });
    }
    fragment.appendChild(row);
  }
  body.replaceChildren(fragment);
  dom.diffTotals.replaceChildren(el('span', '', files.length + (files.length === 1 ? ' file' : ' files')));
  diffCounts(dom.diffTotals, added, deleted);
  if (!truncated) {
    badgeRequest++;
    setDiffBadge(added, deleted);
  } else {
    refreshDiffBadge();
  }
}

export async function loadDiff() {
  const id = state.currentThreadId;
  if (!id || !dom.diffBody) return;
  const loading = el('div', 'diff-empty', 'Reading Git changes…');
  dom.diffTotals?.replaceChildren();
  dom.diffBody.replaceChildren(loading);
  const current = () => dom.diffDrawer?.open && id === state.currentThreadId && loading.parentNode === dom.diffBody;
  try {
    const result = await api('/api/threads/' + encodeURIComponent(id) + '/diff?view=files');
    if (current()) renderDiff(result);
  } catch (err) {
    if (current()) loading.textContent = NOT_GIT_REPO_RE.test(err.message)
      ? 'This folder is not a Git repository.' : err.message;
  }
}
