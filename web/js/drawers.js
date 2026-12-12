/* acp-connector web UI — drawers module. Native ES module, zero build step. */
import { PROVIDER_ORDER, basename, bucketTotal, clampPercent, dom, el, formatCompact, formatCost, loadingNote, safeHttpUrl, state, toast, runtime } from './state.js';
import { api, combinedUsage, formatResetCountdown, normalizeUsageBucket, normalizeUsageSummary, pick, quotaMeterState, sumUsageBuckets } from './api.js';
import { highlightCode } from './markdown.js';
import { closeSidebar, renderQuotaMeters, renderUsageBadge } from './sidebar.js';
import { closeModelPicker, closeSlashPop } from './composer.js';

/* ----------------------------------------------------------- code viewer */

export const MAX_CODE_TABS = 12;

export const codeViewer = {
  tabs: [], /* [{ path, name, lang, line, endLine, content, truncated, binary, isDir, entries, size }] */
  activePath: '',
  timer: null,
  loadSeq: 0, /* monotonic token so stale openCodeTarget results are ignored */
};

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
  dom.copyCodeBtn.hidden = Boolean(tab.isDir || tab.binary || !tab.content);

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

const SVG_NS = 'http://www.w3.org/2000/svg';

function svgNode(tag, attrs = {}, text) {
  const node = document.createElementNS(SVG_NS, tag);
  for (const [key, value] of Object.entries(attrs)) {
    if (value !== undefined && value !== null) node.setAttribute(key, String(value));
  }
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

/* Uppercase metric label + large headline number for a hairline metric card. */
export function buildUsageMetricHead(label, value, unit) {
  const head = el('header', 'usage-metric-head');
  head.appendChild(el('span', 'usage-metric-label', label));
  const figure = el('span', 'usage-metric-value');
  figure.appendChild(el('span', 'usage-metric-number', value));
  if (unit) figure.appendChild(el('span', 'usage-metric-unit', unit));
  head.appendChild(figure);
  return head;
}

/* Zero-dependency monochrome SVG chart: dashed gridlines, right-aligned
   value ticks, bottom window labels, clean bars, and an optional LIMIT line. */
export function buildUsageChart({ points = [], limit = 0, formatValue = formatCompact, ariaLabel = 'Usage chart' } = {}) {
  const width = 320;
  const height = 132;
  const padding = { top: 12, right: 46, bottom: 22, left: 10 };
  const plotW = width - padding.left - padding.right;
  const plotH = height - padding.top - padding.bottom;
  const plotRight = padding.left + plotW;
  const plotBottom = padding.top + plotH;
  const values = points.map((point) => Math.max(0, Number(point.value) || 0));
  const dataMax = Math.max(0, ...values);
  const scaleMax = Math.max(dataMax, limit > 0 ? limit : 0, 1) * 1.08;

  const px = (index) => padding.left + (points.length <= 1 ? plotW / 2 : (index / (points.length - 1)) * plotW);
  const py = (value) => plotBottom - (Math.max(0, Math.min(value, scaleMax)) / scaleMax) * plotH;

  const svg = svgNode('svg', {
    class: 'usage-chart-svg',
    viewBox: `0 0 ${width} ${height}`,
    role: 'img',
    'aria-label': ariaLabel,
  });
  svg.style.display = 'block';
  svg.style.width = '100%';
  svg.style.height = 'auto';

  for (const tick of [scaleMax, scaleMax / 2, 0]) {
    const y = py(tick);
    svg.appendChild(svgNode('line', {
      x1: padding.left,
      x2: plotRight,
      y1: y,
      y2: y,
      stroke: 'rgba(255,255,255,0.08)',
      'stroke-dasharray': '2 3',
      'stroke-width': 1,
    }));
    svg.appendChild(svgNode('text', {
      x: width - 2,
      y: y + 3,
      'text-anchor': 'end',
      fill: 'rgba(255,255,255,0.42)',
      'font-size': 8.5,
      'font-family': 'ui-monospace, SFMono-Regular, Menlo, monospace',
    }, formatValue(tick)));
  }

  if (limit > 0 && limit <= scaleMax) {
    const y = py(limit);
    svg.appendChild(svgNode('line', {
      x1: padding.left,
      x2: plotRight,
      y1: y,
      y2: y,
      stroke: 'rgba(255,255,255,0.32)',
      'stroke-dasharray': '2 3',
      'stroke-width': 1,
    }));
    svg.appendChild(svgNode('text', {
      x: padding.left + 2,
      y: Math.max(padding.top + 7, y - 4),
      fill: 'rgba(255,255,255,0.5)',
      'font-size': 8,
      'letter-spacing': 0.08,
      'font-family': 'ui-monospace, SFMono-Regular, Menlo, monospace',
    }, 'LIMIT'));
  }

  const slot = plotW / Math.max(1, points.length);
  const barW = Math.min(34, slot * 0.46);
  points.forEach((point, index) => {
    const value = Math.max(0, Number(point.value) || 0);
    const x = px(index);
    const top = py(value);
    const barHeight = Math.max(value > 0 ? 2 : 0, plotBottom - top);
    svg.appendChild(svgNode('rect', {
      x: x - barW / 2,
      y: plotBottom - barHeight,
      width: barW,
      height: barHeight,
      rx: 2,
      fill: 'rgba(237,237,237,0.82)',
    }));
    svg.appendChild(svgNode('text', {
      x,
      y: height - 6,
      'text-anchor': 'middle',
      fill: 'rgba(255,255,255,0.42)',
      'font-size': 8.5,
      'font-family': 'ui-monospace, SFMono-Regular, Menlo, monospace',
    }, point.label));
  });

  return svg;
}

/* Hairline key/value row: label left, tabular value right, no dot chrome. */
export function buildUsageMetricRow(label, bucket) {
  const data = bucket || normalizeUsageBucket({});
  const total = bucketTotal(data);
  const row = el('div', 'usage-metric-row');
  row.appendChild(el('span', 'usage-metric-key', label));
  const value = el('span', 'usage-metric-val', `${formatCompact(total)} tok`);
  const parts = [`${data.turns} turn${data.turns === 1 ? '' : 's'}`,
    `in ${formatCompact(data.inputTokens)}`,
    `out ${formatCompact(data.outputTokens)}`];
  if (data.costUsd > 0) parts.push(formatCost(data.costUsd));
  value.title = parts.join(' · ');
  row.appendChild(value);
  return row;
}

export function buildUsageLimitsSection(summary) {
  const today = combinedUsage('today') || sumUsageBuckets([]);
  const week = combinedUsage('week') || sumUsageBuckets([]);
  const allTime = combinedUsage('allTime') || sumUsageBuckets([]);
  const limits = summary.limits;
  const section = el('section', 'usage-section');
  const head = el('div', 'usage-section-head');
  head.appendChild(el('h3', '', 'Daily goal / limit'));
  section.appendChild(head);

  const card = el('section', 'usage-card usage-metric-card');
  const hasTokenLimit = limits.dailyTokens > 0;
  const headline = hasTokenLimit
    ? `${Math.max(0, Math.round(100 - (today.totalTokens / limits.dailyTokens) * 100))}%`
    : formatCompact(today.totalTokens);
  card.appendChild(buildUsageMetricHead('DAILY USAGE', headline, hasTokenLimit ? 'remaining' : 'tokens'));
  card.appendChild(buildUsageChart({
    points: [
      { label: 'Today', value: today.totalTokens },
      { label: '7-Day', value: week.totalTokens },
      { label: 'All-Time', value: allTime.totalTokens },
    ],
    limit: limits.dailyTokens,
    ariaLabel: 'Daily token usage against the daily limit',
  }));
  const rows = el('div', 'usage-metric-rows');
  rows.appendChild(buildUsageMetricRow('Today', today));
  rows.appendChild(buildUsageMetricRow('7-Day', week));
  rows.appendChild(buildUsageMetricRow('All-Time', allTime));
  card.appendChild(rows);
  section.appendChild(card);

  const form = el('div', 'usage-limits-form');
  const tokenField = el('label', 'usage-field');
  tokenField.appendChild(el('span', 'usage-field-label', 'Daily tokens'));
  const tokenInput = el('input', 'usage-limit-input');
  tokenInput.type = 'number';
  tokenInput.min = '0';
  tokenInput.step = '1000';
  tokenInput.placeholder = 'No limit';
  tokenInput.value = limits.dailyTokens > 0 ? String(limits.dailyTokens) : '';
  tokenField.appendChild(tokenInput);

  const costField = el('label', 'usage-field');
  costField.appendChild(el('span', 'usage-field-label', 'Daily cost (USD)'));
  const costInput = el('input', 'usage-limit-input');
  costInput.type = 'number';
  costInput.min = '0';
  costInput.step = '0.01';
  costInput.placeholder = 'No limit';
  costInput.value = limits.dailyCostUsd > 0 ? String(limits.dailyCostUsd) : '';
  costField.appendChild(costInput);

  const save = el('button', 'btn btn-primary usage-save', 'Save limits');
  save.type = 'button';
  save.addEventListener('click', async () => {
    const dailyTokens = Math.max(0, Math.round(Number(tokenInput.value) || 0));
    const dailyCostUsd = Math.max(0, Number(costInput.value) || 0);
    const original = save.textContent;
    save.disabled = true;
    save.textContent = 'Saving…';
    try {
      const raw = await api('/api/usage/limits', {
        method: 'PUT',
        body: { dailyTokens, dailyCostUsd },
      });
      const saved = normalizeUsageSummary({ providers: summary.providers, limits: raw?.limits || { dailyTokens, dailyCostUsd } });
      state.usageSummary = { ...summary, limits: saved.limits };
      renderUsageDrawer();
      renderUsageBadge();
      toast('Daily limits saved', 'info', 2200);
    } catch (err) {
      toast(err.message || 'Could not save limits.', 'error');
    } finally {
      save.disabled = false;
      save.textContent = original;
    }
  });

  form.append(tokenField, costField, save);
  section.appendChild(form);
  return section;
}

export function buildUsageWindowRow(label, bucket) {
  return buildUsageMetricRow(label, bucket);
}

export function buildUsageProviderCard(name, entry) {
  const card = el('section', 'usage-card usage-metric-card');
  const allTime = bucketTotal(entry?.allTime);
  const head = buildUsageMetricHead(name === 'acp' ? 'ANTIGRAVITY' : 'OPENCODE', formatCompact(allTime), 'tokens');
  if (entry?.tier?.name) {
    const tier = el('span', 'tier-pill', entry.tier.name);
    tier.title = entry.tier.id || entry.tier.name;
    head.appendChild(tier);
  }
  card.appendChild(head);

  const points = [
    { label: 'Today', value: bucketTotal(entry?.today) },
    { label: '7-Day', value: bucketTotal(entry?.week) },
    { label: 'All-Time', value: allTime },
  ];
  card.appendChild(buildUsageChart({
    points,
    limit: Number(state.usageSummary?.limits?.dailyTokens) || 0,
    ariaLabel: `${name === 'acp' ? 'Antigravity' : 'OpenCode'} token usage`,
  }));

  const rows = el('div', 'usage-metric-rows');
  rows.appendChild(buildUsageMetricRow('Today', entry?.today));
  rows.appendChild(buildUsageMetricRow('7-Day', entry?.week));
  rows.appendChild(buildUsageMetricRow('All-Time', entry?.allTime));
  card.appendChild(rows);
  if (entry?.quota) card.appendChild(buildUsageQuotaBlock(entry.quota));
  return card;
}

/* Subscription quota block inside a provider card: live windows when present,
   an observed tier otherwise, plus optional console/upgrade link. */
export function buildUsageQuotaBlock(quota) {
  const wrap = el('div', 'usage-quota');
  const head = el('div', 'usage-quota-head');
  head.appendChild(el('span', 'usage-quota-title', 'Subscription quota'));
  if (quota.plan) head.appendChild(el('span', 'usage-quota-plan', quota.plan));
  const source = quota.source === 'tier' ? 'tier' : quota.source === 'live' ? 'live' : '';
  if (source) head.appendChild(el('span', 'usage-quota-source', source));
  wrap.appendChild(head);

  if (quota.windows?.length) {
    const list = el('div', 'usage-quota-windows');
    for (const window of quota.windows) {
      const row = el('div', 'usage-quota-window');
      const top = el('div', 'usage-goal-head');
      top.appendChild(el('span', 'usage-goal-label', window.label));
      const pct = Math.round(clampPercent(window.remainingPercent));
      top.appendChild(el('span', 'usage-goal-value', window.limited ? 'limit reached' : `${pct}% remaining`));
      row.appendChild(top);

      const bar = el('div', 'usage-bar');
      bar.setAttribute('role', 'progressbar');
      bar.setAttribute('aria-label', `${window.label} quota remaining`);
      bar.setAttribute('aria-valuemin', '0');
      bar.setAttribute('aria-valuemax', '100');
      bar.setAttribute('aria-valuenow', String(pct));
      const fill = el('span', 'usage-fill');
      fill.style.width = `${pct}%`;
      const state = quotaMeterState(window);
      if (state) fill.classList.add(`is-${state}`);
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
      quota.source === 'tier' ? 'Upgrade plan' : 'Open usage console');
    link.href = linkUrl;
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    wrap.appendChild(link);
  }
  return wrap;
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
  fragment.appendChild(buildUsageLimitsSection(summary));

  const providerHead = el('div', 'usage-section-head');
  providerHead.appendChild(el('h3', '', 'Providers'));
  fragment.appendChild(providerHead);

  for (const name of PROVIDER_ORDER) {
    fragment.appendChild(buildUsageProviderCard(name, summary.providers?.[name]));
  }

  body.replaceChildren(fragment);
}

export async function loadUsage() {
  const open = Boolean(dom.usageDrawer && !dom.usageDrawer.hidden);
  if (open && !state.usageSummary) dom.usageBody.replaceChildren(loadingNote('Loading usage…'));
  try {
    const raw = await api('/api/usage');
    state.usageSummary = normalizeUsageSummary(raw);
    renderUsageDrawer();
    renderUsageBadge();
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
