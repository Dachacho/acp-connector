/* acp-connector web UI — drawers module. Native ES module, zero build step. */
import { PROVIDER_ORDER, basename, bucketTotal, clampPercent, dom, el, formatCompact, formatCost, loadingNote, safeHttpUrl, state, toast, runtime } from './state.js';
import { api } from './api.js';
import { combinedUsage, formatResetCountdown, normalizeUsageBucket, normalizeUsageSummary, quotaMeterState, sumUsageBuckets } from './usage.js';
import { highlightCode } from './markdown.js';
import { closeSidebar, renderQuotaMeters } from './sidebar.js';
import { closeModelPicker } from './model-picker.js';
import { closeSlashPop } from './commands.js';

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
  const wrapBtn = document.getElementById('wrapCodeBtn');
  if (wrapBtn) {
    wrapBtn.classList.toggle('is-active', wrapped);
    wrapBtn.setAttribute('aria-pressed', String(wrapped));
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
  dom.codeDrawer.classList.remove('is-open');
  if (!keepBackdrop) dom.drawerBackdrop.classList.remove('is-open');
  dom.codeDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(codeViewer.timer);
  codeViewer.timer = setTimeout(() => {
    dom.codeDrawer.hidden = true;
    dom.codeBody.replaceChildren(); /* release large highlighted DOM once hidden */
    if (!keepBackdrop && dom.usageDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}

/* Drop viewer tabs and release their DOM when the active thread/project changes. */
export function resetCodeViewer() {
  codeViewer.tabs = [];
  codeViewer.activePath = '';
  codeViewer.loadSeq += 1; /* a response for the old context must not land here */
  closeCodeViewer();
}

export function activeCodeTab() {
  return codeViewer.tabs.find((t) => t.path === codeViewer.activePath) || null;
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

    btn.addEventListener('click', () => {
      codeViewer.activePath = tab.path;
      renderCodeViewer();
    });
    btn.addEventListener('keydown', (event) => {
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        codeViewer.activePath = tab.path;
        renderCodeViewer();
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
    const next = codeViewer.tabs[Math.min(idx, codeViewer.tabs.length - 1)];
    codeViewer.activePath = next.path;
  }
  renderCodeViewer();
}

/* Syntax highlighting is linear but still builds a span per token, so large
   inputs render as plain text to keep the tab responsive and under budget. */
export function shouldHighlightLine(contentLength, lineLength) {
  return contentLength <= 50000 && lineLength <= 2000;
}

export function renderCodeViewer() {
  renderCodeTabs();
  const tab = activeCodeTab();
  if (!tab) return;

  dom.codeFileName.textContent = tab.name || 'File';
  dom.codeFilePath.textContent = tab.line > 0
    ? `${tab.path}:${tab.line}${tab.endLine > tab.line ? `-${tab.endLine}` : ''}`
    : tab.path;
  dom.codeFilePath.title = tab.path;
  const hideTextActions = Boolean(tab.isDir || tab.binary || !tab.content);
  dom.copyCodeBtn.hidden = hideTextActions;
  const wrapBtn = document.getElementById('wrapCodeBtn');
  if (wrapBtn) wrapBtn.hidden = hideTextActions;
  applyCodeWrap();

  const frag = document.createDocumentFragment();
  if (tab.isDir) {
    if (tab.truncated) {
      frag.appendChild(el('div', 'code-banner', 'Showing first 200 directory entries.'));
    }
    const list = el('ul', 'code-dir-list');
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
      list.appendChild(li);
    }
    if (!sorted.length) {
      list.appendChild(el('li', 'diff-empty', 'Directory is empty.'));
    }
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
  const startLine = tab.line > 0 ? tab.line : 0;
  const endLine = tab.endLine >= startLine && startLine > 0 ? tab.endLine : startLine;

  const table = el('table', 'code-table');
  const tbody = el('tbody');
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
    if (lines[i].length && shouldHighlightLine(contentLength, lines[i].length)) {
      tdSrc.appendChild(highlightCode(lines[i], tab.lang || ''));
    } else {
      tdSrc.textContent = lines[i] || ' ';
    }
    tr.append(tdLn, tdSrc);
    tbody.appendChild(tr);
  }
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
    if (codeViewer.tabs.length) {
      /* Restore the active tab so a failure never leaves "Loading…" behind. */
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
  const parts = [
    `${data.turns} turn${data.turns === 1 ? '' : 's'}`,
    `in ${formatCompact(data.inputTokens)}`,
    `out ${formatCompact(data.outputTokens)}`,
  ];
  if (data.costUsd > 0) parts.push(formatCost(data.costUsd));
  return parts.join(' · ');
}

function buildUsageKpiCell(label, bucket, subtextOverride = '') {
  const data = bucket || normalizeUsageBucket({});
  const total = bucketTotal(data);
  const cell = el('div', 'usage-kpi');
  cell.title = bucketTooltip(data);
  cell.appendChild(el('span', 'usage-kpi-label', label));
  cell.appendChild(el('span', 'usage-kpi-val', formatCompact(total)));
  let sub = subtextOverride;
  if (!sub) {
    if (data.costUsd > 0) sub = formatCost(data.costUsd);
    else if (data.turns > 0) sub = `${data.turns} turn${data.turns === 1 ? '' : 's'}`;
  }
  if (sub) cell.appendChild(el('span', 'usage-kpi-sub', sub));
  return cell;
}

/* Compact 3-column KPI strip + 6px stacked horizontal provider-share bar. */
export function buildUsageOverviewSection(summary) {
  const today = combinedUsage('today') || sumUsageBuckets([]);
  const week = combinedUsage('week') || sumUsageBuckets([]);
  const allTime = combinedUsage('allTime') || sumUsageBuckets([]);

  const section = el('section', 'usage-section');
  const card = el('div', 'usage-card usage-overview-card');

  const kpis = el('div', 'usage-kpi-strip');
  kpis.append(
    buildUsageKpiCell('Today', today),
    buildUsageKpiCell('7-Day', week),
    buildUsageKpiCell('All-Time', allTime),
  );
  card.appendChild(kpis);

  /* Stacked horizontal provider-share bar + compact 1-line legend. */
  const shares = PROVIDER_ORDER.map((name) => ({
    name,
    label: name === 'acp' ? 'Antigravity' : 'OpenCode',
    tokens: bucketTotal(summary.providers?.[name]?.allTime) || bucketTotal(summary.providers?.[name]?.today),
  }));
  const shareTotal = shares.reduce((sum, item) => sum + item.tokens, 0);

  const shareWrap = el('div', 'usage-share');
  const track = el('div', 'usage-share-track');
  track.setAttribute('aria-label', 'Provider token share');
  for (const item of shares) {
    const pct = shareTotal > 0 ? (item.tokens / shareTotal) * 100 : 0;
    if (pct <= 0) continue;
    const seg = el('span', `usage-share-seg is-${item.name}`);
    seg.style.width = `${pct.toFixed(2)}%`;
    seg.title = `${item.label}: ${formatCompact(item.tokens)} (${Math.round(pct)}%)`;
    track.appendChild(seg);
  }
  shareWrap.appendChild(track);

  const legend = el('div', 'usage-share-legend');
  for (const item of shares) {
    const pct = shareTotal > 0 ? Math.round((item.tokens / shareTotal) * 100) : 0;
    const entry = el('span', 'usage-share-item');
    entry.appendChild(el('span', 'usage-share-name', item.label));
    entry.appendChild(el('span', 'usage-share-pct', shareTotal > 0 ? `${pct}%` : '0%'));
    legend.appendChild(entry);
  }
  shareWrap.appendChild(legend);
  card.appendChild(shareWrap);

  section.appendChild(card);
  return section;
}

/* Subscription quota block: live windows when present, an observed tier
   otherwise, plus optional console/upgrade link. */
export function buildUsageQuotaBlock(quota) {
  const wrap = el('div', 'usage-quota');
  const head = el('div', 'usage-quota-head');
  head.appendChild(el('span', 'usage-quota-title', 'Subscription quota'));
  if (quota.plan) head.appendChild(el('span', 'usage-quota-plan', quota.plan));
  const source = quota.source === 'tier' ? 'tier' : quota.source === 'live' ? 'live' : '';
  if (source) head.appendChild(el('span', `usage-quota-source is-${source}`, source));
  wrap.appendChild(head);

  if (quota.windows?.length) {
    const list = el('div', 'usage-quota-windows');
    for (const window of quota.windows) {
      const row = el('div', 'usage-quota-window');
      const top = el('div', 'usage-goal-head');
      top.appendChild(el('span', 'usage-goal-label', window.label));
      const pct = Math.round(clampPercent(window.remainingPercent));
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

      const reset = formatResetCountdown(window.resetsAt);
      if (reset) row.appendChild(el('span', 'usage-quota-reset', reset));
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
      const reset = formatResetCountdown(budget.resetsAt);
      if (reset) row.appendChild(el('span', 'usage-quota-reset', reset));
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
    wrap.appendChild(link);
  }
  return wrap;
}

export function buildUsageQuotasSection(summary) {
  const entries = PROVIDER_ORDER
    .map((name) => ({ name, quota: summary.providers?.[name]?.quota }))
    .filter((item) => Boolean(item.quota));
  if (!entries.length) return null;

  const section = el('section', 'usage-section');
  const head = el('div', 'usage-section-head');
  head.appendChild(el('h3', '', 'Live Subscription Quotas'));
  section.appendChild(head);

  for (const { name, quota } of entries) {
    const card = el('div', 'usage-card usage-quota-card');
    card.dataset.provider = name;
    card.appendChild(buildUsageQuotaBlock(quota));
    section.appendChild(card);
  }
  return section;
}

export function buildUsageProviderCard(name, entry) {
  const card = el('section', 'usage-card usage-provider-card');
  const head = el('div', 'usage-provider-head');
  const titleWrap = el('div', 'usage-provider-title');
  titleWrap.appendChild(el('span', 'usage-provider-name', name === 'acp' ? 'Antigravity' : 'OpenCode'));
  if (entry?.tier?.name) {
    const tier = el('span', 'tier-pill', entry.tier.name);
    tier.title = entry.tier.id || entry.tier.name;
    titleWrap.appendChild(tier);
  }
  head.appendChild(titleWrap);
  head.appendChild(el('span', 'usage-provider-total', `${formatCompact(bucketTotal(entry?.allTime))} tok`));
  card.appendChild(head);

  const stats = el('div', 'usage-provider-stats');
  for (const [label, bucket] of [
    ['Today', entry?.today],
    ['7-Day', entry?.week],
    ['All-Time', entry?.allTime],
  ]) {
    const cell = el('div', 'usage-provider-stat');
    cell.title = bucketTooltip(bucket);
    cell.appendChild(el('span', 'usage-provider-stat-label', label));
    cell.appendChild(el('span', 'usage-provider-stat-val', formatCompact(bucketTotal(bucket))));
    stats.appendChild(cell);
  }
  card.appendChild(stats);
  return card;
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
  fragment.appendChild(buildUsageOverviewSection(summary));

  const quotas = buildUsageQuotasSection(summary);
  if (quotas) fragment.appendChild(quotas);

  const providerSection = el('section', 'usage-section');
  const providerHead = el('div', 'usage-section-head');
  providerHead.appendChild(el('h3', '', 'Providers'));
  providerSection.appendChild(providerHead);
  for (const name of PROVIDER_ORDER) {
    providerSection.appendChild(buildUsageProviderCard(name, summary.providers?.[name]));
  }
  fragment.appendChild(providerSection);

  body.replaceChildren(fragment);
}

export async function loadUsage() {
  const open = Boolean(dom.usageDrawer && !dom.usageDrawer.hidden);
  if (open && !state.usageSummary) dom.usageBody.replaceChildren(loadingNote('Loading usage…'));
  try {
    const raw = await api('/api/usage');
    state.usageSummary = normalizeUsageSummary(raw);
    renderUsageDrawer();
    renderQuotaMeters();
  } catch (err) {
    if (!open) return;
    const box = el('div', 'diff-empty');
    box.appendChild(el('span', 'big', '!'));
    box.appendChild(document.createTextNode(err.message || 'Could not load usage.'));
    dom.usageBody.replaceChildren(box);
    toast(err.message || 'Could not load usage.', 'error');
  }
}

export function scheduleUsageRefresh() {
  clearTimeout(runtime.usageRefreshTimer);
  runtime.usageRefreshTimer = setTimeout(() => {
    runtime.usageRefreshTimer = 0;
    loadUsage();
  }, 1200);
}

export function openUsageDrawer() {
  if (!dom.usageDrawer) return;
  closeSidebar();
  closeModelPicker();
  closeSlashPop();
  closeCodeViewer(true);
  clearTimeout(runtime.usageTimer);
  dom.usageDrawer.hidden = false;
  dom.drawerBackdrop.hidden = false;
  dom.usageDrawer.setAttribute('aria-hidden', 'false');
  requestAnimationFrame(() => {
    dom.drawerBackdrop.classList.add('is-open');
    dom.usageDrawer.classList.add('is-open');
  });
  loadUsage();
}

export function closeUsageDrawer(keepBackdrop = false) {
  if (!dom.usageDrawer || dom.usageDrawer.hidden) return;
  dom.usageDrawer.classList.remove('is-open');
  if (!keepBackdrop) dom.drawerBackdrop.classList.remove('is-open');
  dom.usageDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(runtime.usageTimer);
  runtime.usageTimer = setTimeout(() => {
    dom.usageDrawer.hidden = true;
    if (!keepBackdrop && dom.codeDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}
