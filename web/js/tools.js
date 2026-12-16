/* acp-connector web UI — tools module. Native ES module, zero build step. */
import { el, state, svgIcon } from './state.js';

const LEADING_SLASH_RE = /^\/+/;
const SUBAGENT_PREFIX_RE = /^subagent\s*·\s*/i;
const UNDERSCORE_RE = /_/g;
const FAILED_TOOL_RE = /fail|error/;
const TOOL_WHITESPACE_RE = /\s/;

export const TOOL_VERBS = {
  read_file: 'Read',
  read: 'Read',
  view_file: 'Read',
  edit_file: 'Edited',
  write_file: 'Wrote',
  write: 'Wrote',
  replace_file_content: 'Edited',
  multi_replace_file_content: 'Edited',
  run_command: 'Ran',
  bash: 'Ran',
  shell: 'Ran',
  execute: 'Ran',
  commandexecution: 'Ran',
  filechange: 'Edited',
  mcptoolcall: 'MCP call',
  websearch: 'Searched web',
  grep: 'Searched',
  grep_search: 'Searched',
  ripgrep: 'Searched',
  search: 'Searched',
  glob: 'Listed',
  find_by_name: 'Listed',
  list_dir: 'Listed',
  ls: 'Listed',
  search_web: 'Searched web',
  web_search: 'Searched web',
  delegate_task: 'Delegated',
  cancel_task: 'Cancelled',
  /* OpenCode infers "file" from a path argument without saying whether it
     read or wrote, so stay honest instead of guessing "Read". */
  file: 'Touched',
  fetch: 'Fetched',
  call_mcp_tool: 'MCP call',
  update_steps: 'Updated plan',
  schedule: 'Scheduled check',
  ask_question: 'Asked you',
  invoke_subagent: 'Started subagent',
  define_subagent: 'Defined subagent',
  manage_task: 'Managed task',
  task_result: 'Checked task',
  /* Claude Code tool names (claude-agent-acp), lowercased by formatToolLabel. */
  edit: 'Edited',
  multiedit: 'Edited',
  notebookedit: 'Edited',
  webfetch: 'Fetched',
  todowrite: 'Updated plan',
};

export function shortenToolDetail(raw) {
  let text = String(raw || '').trim();
  if (!text || text === 'no output') return '';
  const cwd = state.currentThread?.cwd || '';
  if (cwd && text.startsWith(cwd)) {
    let rel = text.slice(cwd.length).replace(LEADING_SLASH_RE, '');
    if (rel) text = rel;
  }
  return text.length > 90 ? `${text.slice(0, 89)}…` : text;
}

export function formatToolLabel(name) {
  /* Child-thread tools arrive as "Subagent · run_command"; label by the tool. */
  const raw = String(name || 'tool').trim().replace(SUBAGENT_PREFIX_RE, '');
  const key = raw.toLowerCase();
  /* Own-property check only: a plain-object lookup would resolve "constructor",
     "__proto__", "toString" etc. through Object.prototype and return non-strings. */
  if (Object.hasOwn(TOOL_VERBS, key)) return TOOL_VERBS[key];
  return (raw || 'tool').replace(UNDERSCORE_RE, ' ');
}

export function describeTool(name, detail) {
  const verb = formatToolLabel(name);
  const short = shortenToolDetail(detail);
  return short ? `${verb} ${short}` : verb;
}

export function toolBucketForName(name) {
  const verb = formatToolLabel(name);
  switch (verb) {
    case 'Read': return 'read';
    case 'Edited':
    case 'Wrote': return 'edited';
    case 'Ran': return 'ran';
    case 'Searched': return 'searched';
    case 'Listed': return 'listed';
    case 'Searched web': return 'web';
    case 'Delegated': return 'delegated';
    case 'Touched': return 'touched';
    default: return 'other';
  }
}

function bucketVerbLabel(bucket) {
  switch (bucket) {
    case 'read': return 'Read';
    case 'edited': return 'Edited';
    case 'ran': return 'Ran';
    case 'searched': return 'Searched';
    case 'listed': return 'Listed';
    case 'web': return 'Searched web';
    case 'delegated': return 'Delegated';
    case 'touched': return 'Touched';
    default: return 'Other';
  }
}

export function isFailedTool(item) {
  const value = String(item?.state || item?.status || '').toLowerCase();
  return FAILED_TOOL_RE.test(value);
}

function toolBucketPhrase(bucket, count) {
  switch (bucket) {
    case 'read': return count === 1 ? 'read 1 file' : `read ${count} files`;
    case 'edited': return count === 1 ? 'edited 1 file' : `edited ${count} files`;
    case 'ran': return count === 1 ? 'ran 1 command' : `ran ${count} commands`;
    case 'searched': return count === 1 ? '1 search' : `${count} searches`;
    case 'listed': return count === 1 ? 'listed 1 folder' : `listed ${count} folders`;
    case 'web': return count === 1 ? '1 web search' : `${count} web searches`;
    case 'delegated': return count === 1 ? 'delegated 1 task' : `delegated ${count} tasks`;
    case 'touched': return count === 1 ? 'touched 1 file' : `touched ${count} files`;
    default: return count === 1 ? '1 other tool' : `${count} other tools`;
  }
}

export function summarizeTools(items) {
  const list = (Array.isArray(items) ? items : []).filter(Boolean);
  if (!list.length) return '';
  const failedCount = list.filter(isFailedTool).length;
  if (list.length === 1) {
    const base = describeTool(list[0].name, list[0].detail);
    return failedCount ? `${base} · ${failedCount} failed` : base;
  }
  const order = ['read', 'edited', 'touched', 'ran', 'searched', 'listed', 'web', 'delegated', 'other'];
  const counts = Object.create(null);
  for (const bucket of order) counts[bucket] = 0;
  for (const item of list) counts[toolBucketForName(item.name)] += 1;
  const present = order.filter((bucket) => counts[bucket] > 0);
  const phrases = present.slice(0, 3).map((bucket) => toolBucketPhrase(bucket, counts[bucket]));
  let result = phrases.join(' · ');
  if (present.length > 3) {
    const remaining = present.slice(3).reduce((sum, bucket) => sum + counts[bucket], 0);
    result += ` · +${remaining} more`;
  }
  if (failedCount) result += ` · ${failedCount} failed`;
  return result ? result.charAt(0).toUpperCase() + result.slice(1) : result;
}

function svgChildElement(parent, tag, attrs) {
  const node = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [key, value] of Object.entries(attrs || {})) node.setAttribute(key, value);
  parent.appendChild(node);
  return node;
}

export function createToolIcon(bucket) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('class', 'tool-run-icon');
  svg.setAttribute('width', '16');
  svg.setAttribute('height', '16');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.6');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  svg.setAttribute('aria-hidden', 'true');
  switch (bucket) {
    case 'read':
    case 'touched':
      svgChildElement(svg, 'path', { d: 'M6 2h8l4 4v16H6z' });
      svgChildElement(svg, 'path', { d: 'M14 2v4h4' });
      svgChildElement(svg, 'path', { d: 'M9 12h6M9 16h6' });
      break;
    case 'edited':
      svgChildElement(svg, 'path', { d: 'M12 20h9' });
      svgChildElement(svg, 'path', { d: 'M16.5 3.5a2.12 2.12 0 0 1 3 3L7 19l-4 1 1-4Z' });
      break;
    case 'ran':
      svgChildElement(svg, 'path', { d: 'M4 6l6 6-6 6' });
      svgChildElement(svg, 'path', { d: 'M12 19h8' });
      break;
    case 'searched':
    case 'web':
      svgChildElement(svg, 'circle', { cx: '11', cy: '11', r: '7' });
      svgChildElement(svg, 'path', { d: 'm21 21-4.3-4.3' });
      break;
    case 'listed':
      svgChildElement(svg, 'path', { d: 'M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z' });
      break;
    case 'delegated':
      svgChildElement(svg, 'path', { d: 'M5 12h14' });
      svgChildElement(svg, 'path', { d: 'm13 6 6 6-6 6' });
      break;
    default:
      svgChildElement(svg, 'circle', { cx: '12', cy: '12', r: '4', fill: 'currentColor', stroke: 'none' });
      break;
  }
  return svg;
}

/* Known buckets merge across tool names (read_file + view_file are both
   "Read"); unknown tools only merge with the same tool, so a run never hides
   unrelated calls behind a vague "Other" label. */
function toolRunKey(name) {
  const bucket = toolBucketForName(name);
  return bucket === 'other' ? `other:${formatToolLabel(name)}` : bucket;
}

function toolRunLabel(bucket, name) {
  if (bucket !== 'other') return bucketVerbLabel(bucket);
  const label = formatToolLabel(name);
  return label.charAt(0).toUpperCase() + label.slice(1);
}

function groupConsecutiveTools(items) {
  const runs = [];
  for (const item of items || []) {
    const bucket = toolBucketForName(item?.name);
    const key = toolRunKey(item?.name);
    const last = runs[runs.length - 1];
    if (last && last.key === key) last.items.push(item);
    else runs.push({ bucket, key, label: toolRunLabel(bucket, item?.name), items: [item] });
  }
  return runs;
}

export function syncToolRun(run) {
  if (!run || !run.node) return;
  const tools = Array.isArray(run.tools) ? run.tools : [];
  if (run.labelEl && tools.length) {
    run.labelEl.textContent = `${run.label || bucketVerbLabel(run.bucket)} ×${tools.length}`;
  }
  if (run.multi) {
    const anyFailed = tools.some((tool) => isFailedTool(tool));
    const anyRunning = tools.some((tool) => String(tool.state || tool.status || '').toLowerCase() === 'running');
    run.node.classList.toggle('is-failed', anyFailed);
    run.node.classList.toggle('is-running', anyRunning);
  }
}

export function appendToolToGroup(wrap, tool) {
  if (!wrap || !tool) return null;
  if (!Array.isArray(wrap.items)) wrap.items = [];
  if (!Array.isArray(wrap.runs)) wrap.runs = [];
  const bucket = toolBucketForName(tool.name);
  const key = toolRunKey(tool.name);
  tool.bucket = bucket;
  let run = wrap.runs[wrap.runs.length - 1];
  if (run && run.key === key) {
    if (!run.multi) {
      const detailsEl = el('details', 'tool-run');
      const headEl = el('summary', 'tool-run-head');
      const labelEl = el('span', 'tool-run-label');
      const chevEl = svgIcon('chevron', 'ic tool-run-chev');
      headEl.append(createToolIcon(bucket), labelEl, chevEl);
      const bodyEl = el('div', 'tool-run-body');
      detailsEl.append(headEl, bodyEl);
      wrap.body.insertBefore(detailsEl, run.node);
      run.node.remove();
      if (run.node.classList) run.node.classList.remove('tool-run');
      const firstTool = run.tools?.[0];
      if (firstTool?.icon) { firstTool.icon.remove(); firstTool.icon = null; }
      bodyEl.appendChild(run.node);
      run.node = detailsEl;
      run.body = bodyEl;
      run.labelEl = labelEl;
      run.head = headEl;
      run.multi = true;
    }
    if (tool.icon) { tool.icon.remove(); tool.icon = null; }
    run.body.appendChild(tool.details);
    run.tools.push(tool);
    tool.run = run;
    syncToolRun(run);
  } else {
    if (tool.details?.classList) tool.details.classList.add('tool-run');
    run = {
      bucket,
      key,
      label: toolRunLabel(bucket, tool.name),
      node: tool.details,
      body: null,
      labelEl: null,
      head: null,
      icon: tool.icon || null,
      tools: [tool],
      multi: false,
    };
    tool.run = run;
    wrap.body.appendChild(tool.details);
    wrap.runs.push(run);
  }
  wrap.items.push(tool);
  return run;
}

export function parseToolSummaryLine(content) {
  const raw = String(content || '').trim();
  const idx = raw.indexOf(':');
  if (idx > 0 && idx < 40 && !TOOL_WHITESPACE_RE.test(raw.slice(0, idx))) {
    return { name: raw.slice(0, idx).trim(), detail: raw.slice(idx + 1).trim() };
  }
  return { name: 'tool', detail: raw };
}

function createPersistedToolRow(item, withIcon = false) {
  const row = el('div', 'tool-row-static');
  if (withIcon) row.appendChild(createToolIcon(toolBucketForName(item.name)));
  row.append(el('span', 'tool-name', formatToolLabel(item.name)));
  const short = shortenToolDetail(item.detail);
  if (short) {
    const det = el('span', 'tool-detail', short);
    det.title = item.detail;
    row.appendChild(det);
  }
  return row;
}

export function renderPersistedToolGroup(items) {
  const group = el('details', 'tool-group is-done');
  const head = el('summary', 'tool-group-head');
  const parsed = (Array.isArray(items) ? items : []).map((m) => {
    if (typeof m === 'string') return parseToolSummaryLine(m);
    if (m && typeof m === 'object' && typeof m.content === 'string') {
      const parsedItem = parseToolSummaryLine(m.content);
      if (m.state || m.status) parsedItem.state = m.state || m.status;
      return parsedItem;
    }
    if (m && typeof m === 'object' && (m.name || m.detail)) {
      return { name: m.name || 'tool', detail: m.detail || '', state: m.state || m.status || '' };
    }
    return parseToolSummaryLine(m?.content || '');
  });
  const labelText = summarizeTools(parsed);
  /* Persisted groups are completed history; failed calls stay subtle inside
     the expanded list instead of turning the group summary red. */
  group.classList.remove('is-failed');
  group.classList.add('is-done');
  head.append(
    svgIcon('pulse', 'ic activity-icon'),
    el('span', 'tool-group-label', labelText),
    svgIcon('chevron', 'ic tool-group-chev'),
  );
  const body = el('div', 'tool-group-body');
  const bodyFragment = document.createDocumentFragment();
  for (const run of groupConsecutiveTools(parsed)) {
    if (run.items.length === 1) {
      const row = createPersistedToolRow(run.items[0], true);
      row.classList.add('tool-run');
      if (isFailedTool(run.items[0])) row.classList.add('is-failed');
      bodyFragment.appendChild(row);
    } else {
      const detailsEl = el('details', 'tool-run');
      if (run.items.some(isFailedTool)) detailsEl.classList.add('is-failed');
      const runHead = el('summary', 'tool-run-head');
      runHead.append(
        createToolIcon(run.bucket),
        el('span', 'tool-run-label', `${run.label} ×${run.items.length}`),
        svgIcon('chevron', 'ic tool-run-chev'),
      );
      const runBody = el('div', 'tool-run-body');
      const runBodyFragment = document.createDocumentFragment();
      for (const item of run.items) runBodyFragment.appendChild(createPersistedToolRow(item));
      runBody.appendChild(runBodyFragment);
      detailsEl.append(runHead, runBody);
      bodyFragment.appendChild(detailsEl);
    }
  }
  body.appendChild(bodyFragment);
  group.append(head, body);
  return group;
}
