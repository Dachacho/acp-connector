/* acp-connector web UI — drawers module. Native ES module, zero build step. */
import { PROVIDER_ORDER, basename, bucketTotal, clampPercent, dom, el, formatCompact, formatCost, loadingNote, providerLabel, safeHttpUrl, state, toast, runtime } from './state.js';
import { api, combinedUsage, contentText, formatResetCountdown, normalizeUsageBucket, normalizeUsageSummary, pick, quotaMeterState, sumUsageBuckets } from './api.js';
import { highlightCode } from './markdown.js';
import { closeSidebar, renderQuotaMeters, renderUsageBadge } from './sidebar.js';
import { closeModelPicker, closeSlashPop } from './composer.js';

export function diffStrings(raw) {
  if (typeof raw === 'string') return { status: '', diff: raw };
  if (Array.isArray(raw)) return { status: '', diff: raw.map(contentText).join('\n') };
  if (!raw || typeof raw !== 'object') return { status: '', diff: '' };

  const stringish = (value) => {
    if (value === undefined || value === null) return '';
    if (typeof value === 'string') return value;
    if (Array.isArray(value)) return value.map(contentText).join('\n');
    return contentText(value);
  };

  return {
    status: stringish(pick(raw, 'status', 'statusText', 'status_short', 'porcelain', 'shortStatus')),
    diff: stringish(pick(raw, 'diff', 'patch', 'output', 'text', 'unified')),
  };
}

export function diffLineKind(line) {
  if (line.startsWith('diff --git') || line.startsWith('index ') || line.startsWith('new file')
    || line.startsWith('deleted file') || line.startsWith('similarity ') || line.startsWith('rename ')
    || line.startsWith('old mode') || line.startsWith('new mode') || line.startsWith('\\')) {
    return 'meta';
  }
  if (line.startsWith('+++') || line.startsWith('---')) return 'meta';
  if (line.startsWith('@@')) return 'hunk';
  if (line.startsWith('+')) return 'add';
  if (line.startsWith('-')) return 'del';
  return 'ctx';
}

export function renderDiff(raw) {
  const { status, diff } = diffStrings(raw);
  const fragment = document.createDocumentFragment();
  const trimmed = diff.replace(/\r\n?/g, '\n').replace(/\n+$/, '');
  const diffLines = trimmed ? trimmed.split('\n') : [];
  const statusText = status.trim();

  if (!statusText && !trimmed) {
    const empty = el('div', 'diff-empty');
    empty.appendChild(el('span', 'big', 'clean'));
    empty.appendChild(document.createTextNode('No changes in this working directory.'));
    fragment.appendChild(empty);
    dom.diffBody.replaceChildren(fragment);
    return;
  }

  if (trimmed) {
    let added = 0;
    let removed = 0;
    for (const line of diffLines) {
      if (line.startsWith('+') && !line.startsWith('+++')) added++;
      else if (line.startsWith('-') && !line.startsWith('---')) removed++;
    }
    const stats = el('div', 'diff-stats');
    stats.appendChild(el('span', '', `${diffLines.length} lines`));
    stats.appendChild(el('span', 'add', `+${added}`));
    stats.appendChild(el('span', 'del', `-${removed}`));
    fragment.appendChild(stats);
  }

  if (statusText) {
    fragment.appendChild(el('div', 'diff-section-label', 'git status --short'));
    fragment.appendChild(el('pre', 'diff-status', statusText));
  }

  if (trimmed) {
    fragment.appendChild(el('div', 'diff-section-label', 'git diff'));
    const lines = el('div', 'diff-lines');
    const limit = 5000;
    for (let i = 0; i < diffLines.length; i++) {
      if (i >= limit) {
        lines.appendChild(el('span', 'diff-line is-meta', `… diff truncated at ${limit} lines`));
        break;
      }
      const line = diffLines[i];
      const kind = diffLineKind(line);
      const row = el('span', `diff-line is-${kind}`);
      row.textContent = line || ' ';
      lines.appendChild(row);
    }
    fragment.appendChild(lines);
  }

  dom.diffBody.replaceChildren(fragment);
  dom.diffBody.scrollTop = 0;
}

export async function loadDiff() {
  const threadId = state.currentThreadId;
  if (!threadId) return;

  dom.diffCwd.textContent = state.currentThread?.cwd || '';
  dom.diffBody.replaceChildren(loadingNote('Reading git diff…'));

  try {
    const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/diff`);
    if (state.currentThreadId !== threadId) return;
    renderDiff(raw);
  } catch (err) {
    if (state.currentThreadId !== threadId) return;
    const box = el('div', 'diff-empty');
    box.appendChild(el('span', 'big', '!'));
    box.appendChild(document.createTextNode(err.message || 'Could not read the git diff.'));
    dom.diffBody.replaceChildren(box);
  }
}

export function openDiff() {
  if (!state.currentThreadId) return;
  closeCodeViewer(true);
  closeUsageDrawer(true);
  clearTimeout(runtime.drawerTimer);
  dom.diffDrawer.hidden = false;
  dom.drawerBackdrop.hidden = false;
  dom.diffDrawer.setAttribute('aria-hidden', 'false');
  requestAnimationFrame(() => {
    dom.drawerBackdrop.classList.add('is-open');
    dom.diffDrawer.classList.add('is-open');
  });
  loadDiff();
}

export function closeDiff(keepBackdrop = false) {
  if (!dom.diffDrawer || dom.diffDrawer.hidden) return;
  dom.diffDrawer.classList.remove('is-open');
  if (!keepBackdrop) dom.drawerBackdrop.classList.remove('is-open');
  dom.diffDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(runtime.drawerTimer);
  runtime.drawerTimer = setTimeout(() => {
    dom.diffDrawer.hidden = true;
    dom.diffBody.replaceChildren(); /* release large diff DOM once hidden */
    if (!keepBackdrop && dom.codeDrawer?.hidden && dom.usageDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}

/* ----------------------------------------------------------- code viewer */

export const MAX_CODE_TABS = 12;

export const codeViewer = {
  tabs: [], /* [{ path, name, lang, line, endLine, content, truncated, binary, isDir, entries, size }] */
  activePath: '',
  timer: null,
  loadSeq: 0, /* monotonic token so stale openCodeTarget results are ignored */
};

export function showCodeDrawer() {
  closeDiff(true);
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
    if (!keepBackdrop && dom.diffDrawer?.hidden && dom.usageDrawer?.hidden) dom.drawerBackdrop.hidden = true;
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

export function usageGoal(label, used, limit, formatter) {
  const pct = limit > 0 ? Math.max(0, (used / limit) * 100) : 0;
  const row = el('div', 'usage-goal');
  const head = el('div', 'usage-goal-head');
  head.appendChild(el('span', 'usage-goal-label', label));
  head.appendChild(el('span', 'usage-goal-value', `${formatter(used)} / ${formatter(limit)}`));
  const bar = el('div', 'usage-bar');
  bar.setAttribute('role', 'progressbar');
  bar.setAttribute('aria-label', `${label} daily goal`);
  bar.setAttribute('aria-valuemin', '0');
  bar.setAttribute('aria-valuemax', String(limit));
  bar.setAttribute('aria-valuenow', String(Math.min(used, limit)));
  const fill = el('span', 'usage-fill');
  const capped = Math.min(100, pct);
  fill.style.width = `${capped.toFixed(1)}%`;
  if (pct >= 90) fill.classList.add('is-danger');
  else if (pct >= 70) fill.classList.add('is-warn');
  bar.appendChild(fill);
  row.append(head, bar);
  return row;
}

export function buildUsageLimitsSection(summary) {
  const today = combinedUsage('today') || sumUsageBuckets([]);
  const limits = summary.limits;
  const section = el('section', 'usage-section');
  const head = el('div', 'usage-section-head');
  head.appendChild(el('h3', '', 'Daily goal / limit'));
  head.appendChild(el('span', 'usage-section-sub', 'Resets at local midnight'));
  section.appendChild(head);

  if (limits.dailyTokens > 0 || limits.dailyCostUsd > 0) {
    const goals = el('div', 'usage-goals');
    if (limits.dailyTokens > 0) goals.appendChild(usageGoal('Tokens', today.totalTokens, limits.dailyTokens, formatCompact));
    if (limits.dailyCostUsd > 0) goals.appendChild(usageGoal('Cost', today.costUsd, limits.dailyCostUsd, formatCost));
    section.appendChild(goals);
  }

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
  const data = bucket || normalizeUsageBucket({});
  const total = bucketTotal(data);
  const row = el('div', 'usage-row');
  row.appendChild(el('span', 'usage-row-window', label));
  row.appendChild(el('span', 'usage-row-total', `${formatCompact(total)} tok`));

  const parts = [`${data.turns} turn${data.turns === 1 ? '' : 's'}`,
    `in ${formatCompact(data.inputTokens)}`,
    `out ${formatCompact(data.outputTokens)}`];
  const cached = data.cachedReadTokens + data.cachedWriteTokens;
  if (cached > 0) parts.push(`cached ${formatCompact(cached)}`);
  if (data.thoughtTokens > 0) parts.push(`thought ${formatCompact(data.thoughtTokens)}`);
  row.appendChild(el('span', 'usage-row-detail', parts.join(' · ')));
  row.appendChild(el('span', 'usage-row-cost', formatCost(data.costUsd)));
  return row;
}

export function buildUsageProviderCard(name, entry) {
  const card = el('section', 'usage-card');
  const head = el('header', 'usage-card-head');
  const title = el('div', 'usage-card-title');
  title.appendChild(el('h3', '', name === 'acp' ? 'Antigravity (ACP)' : 'OpenCode (DeepSeek)'));
  title.appendChild(el('span', 'usage-card-sub', `${providerLabel(name)} provider`));
  head.appendChild(title);
  if (entry?.tier?.name) {
    const tier = el('span', 'tier-pill', entry.tier.name);
    tier.title = entry.tier.id || entry.tier.name;
    head.appendChild(tier);
  }
  card.appendChild(head);

  const rows = el('div', 'usage-rows');
  rows.appendChild(buildUsageWindowRow('Today', entry?.today));
  rows.appendChild(buildUsageWindowRow('7-Day', entry?.week));
  rows.appendChild(buildUsageWindowRow('All-Time', entry?.allTime));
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
  providerHead.appendChild(el('span', 'usage-section-sub', 'Local telemetry'));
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
  closeDiff(true);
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
    if (!keepBackdrop && dom.diffDrawer?.hidden && dom.codeDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}
