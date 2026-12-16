/* acp-connector web UI — markdown module. Native ES module, zero build step. */
import { el, state, toast, svgIcon } from './state.js';
import { api } from './api.js';

export const FENCE_RE = /^\s{0,3}(```+|~~~+)\s*(.*)$/;

/* Only the opening sequence is matched by regex; the optional closing `#` run
   is stripped by stripClosingHashes() so no pattern backtracks over spaces. */
export const HEADING_RE = /^\s{0,3}(#{1,6})\s+(.*)$/;

export const HR_RE = /^\s{0,3}(?:-{3,}|\*{3,}|_{3,})\s*$/;

export const LIST_ITEM_RE = /^(\s*)(?:([-*+])|(\d{1,9})[.)])\s+(.*)$/;

export const TASK_RE = /^\[([ xX])\]\s+(.*)$/;

export const QUOTE_RE = /^\s{0,3}>\s?(.*)$/;

const TABLE_SEP_CELL_RE = /^:?-{3,}:?$/;

export const BARE_URL_RE = /^https?:\/\/[^\s<>()]+(?:\([^\s<>()]*\)[^\s<>()]*)*/i;

/* Sticky variants used by renderInline so scanning never allocates a tail
   slice of the whole string at each candidate position. */
const AUTOLINK_STICKY_RE = /<((?:https?:\/\/|mailto:|file:\/\/)[^\s>]+)>/iy;
const BARE_URL_STICKY_RE = /https?:\/\/[^\s<>()]+(?:\([^\s<>()]*\)[^\s<>()]*)*/iy;

const EXTERNAL_SCHEME_RE = /^(https?:|mailto:)/i;
const FILE_URL_RE = /^file:\/\//i;
const UNSAFE_SCHEME_RE = /^[a-z][a-z0-9+.-]*:/i;
const WINDOWS_DRIVE_RE = /^[a-z]:[\\/]/i;
const LOCAL_PATH_RE = /^[A-Za-z0-9._-]+(?:\/[A-Za-z0-9._@+-]+)*(?:#L\d+(?:-L?\d+)?|:\d+(?::\d+)?)?$/;
const SAFE_LANG_RE = /[^a-z0-9+#._-]/g;
const WORD_CHAR_RE = /\w/;
const WHITESPACE_RE = /\s/;
const INLINE_CODE_TRIM_RE = /^ | $/g;
const WORD_CHAR_CLASS_RE = /[A-Za-z0-9_]/;
const TRAILING_URL_PUNCT_RE = /[.,;:!?]$/;
const MAILTO_PREFIX_RE = /^mailto:/i;
const FENCE_CLOSE_RE = /^\s{0,3}(```+|~~~+)\s*$/;
const CRLF_RE = /\r\n?/g;
const TAB_RE = /\t/g;
const FENCE_LANG_SPACE_RE = /\s+/;
const FENCE_LANG_QUOTES_RE = /^["']+|["']+$/g;
const FENCE_LANG_BRACE_RE = /^\{\.([\w+#._-]+)/;

export const ESCAPABLE = new Set(['\\', '`', '*', '_', '~', '[', ']', '(', ')', '#', '>', '-', '+', '.', '!', '|', '{', '}']);

export const MAX_MD_DEPTH = 24;

/* Linear-time check for a GFM table delimiter row such as `| :--- | ---: |`.
   Split on `|` and validate each cell instead of using a regex, whose nested
   whitespace/alternation groups backtrack quadratically on long lines. */
export function isTableSeparator(line) {
  let text = String(line ?? '').trim();
  if (text.startsWith('|')) text = text.slice(1);
  if (text.endsWith('|')) text = text.slice(0, -1);
  const cells = text.split('|');
  if (cells.length < 2) return false;
  for (const cell of cells) {
    if (!TABLE_SEP_CELL_RE.test(cell.trim())) return false;
  }
  return true;
}

/* Strip an optional closing `#` sequence and surrounding whitespace from ATX
   heading text, without regex backtracking. Same result as the former
   `(.*?)\s*#*\s*$` pattern. */
export function stripClosingHashes(text) {
  const body = text.trimEnd();
  let end = body.length;
  while (end > 0 && body.charCodeAt(end - 1) === 35 /* '#' */) end -= 1;
  return body.slice(0, end).trimEnd();
}

/* Returns { level, text } for an ATX heading line, or null. */
export function parseHeading(line) {
  const match = HEADING_RE.exec(line);
  if (!match) return null;
  return { level: match[1].length, text: stripClosingHashes(match[2]) };
}

export function isTableStart(lines, index) {
  if (index + 1 >= lines.length) return false;
  const head = lines[index];
  const sep = lines[index + 1];
  if (!head || !head.includes('|') || !isTableSeparator(sep)) return false;
  return splitTableRow(head).length >= 2;
}

export function splitTableRow(line) {
  let trimmed = String(line || '').trim();
  if (trimmed.startsWith('|')) trimmed = trimmed.slice(1);
  if (trimmed.endsWith('|') && !trimmed.endsWith('\\|')) trimmed = trimmed.slice(0, -1);
  const cells = [];
  let current = '';
  let start = 0;
  for (let i = 0; i < trimmed.length; i++) {
    const ch = trimmed[i];
    if (ch === '\\' && trimmed[i + 1] === '|') {
      current += `${trimmed.slice(start, i)}|`;
      i++;
      start = i + 1;
      continue;
    }
    if (ch === '`') {
      let run = 1;
      while (trimmed[i + run] === '`') run++;
      const closeStr = run === 1 ? '`' : '`'.repeat(run);
      const close = trimmed.indexOf(closeStr, i + run);
      if (close > i + run) {
        current += trimmed.slice(start, close + run);
        i = close + run - 1;
        start = i + 1;
        continue;
      }
      /* Unclosed run: leave it in the pending slice and skip ahead in one step. */
      i += run - 1;
      continue;
    }
    if (ch === '|') {
      current += trimmed.slice(start, i);
      cells.push(current.trim());
      current = '';
      start = i + 1;
      continue;
    }
  }
  current += trimmed.slice(start);
  cells.push(current.trim());
  return cells;
}

export function tableAlignments(sepLine) {
  return splitTableRow(sepLine).map((cell) => {
    const left = cell.startsWith(':');
    const right = cell.endsWith(':');
    if (left && right) return 'center';
    if (right) return 'right';
    return 'left';
  });
}

export function isBlockStart(lines, index) {
  const line = lines[index];
  return FENCE_RE.test(line) || HEADING_RE.test(line) || HR_RE.test(line)
    || LIST_ITEM_RE.test(line) || QUOTE_RE.test(line) || isTableStart(lines, index);
}

const IMAGE_PATH_RE = /\.(?:a?png|jpe?g|webp|gif|avif|bmp|ico|svg)$/i;

/* Classify before deciding whether a link can be previewed. */
export function classifyLink(raw) {
  const url = String(raw || '').trim();
  if (!url || url.startsWith('//')) return null;
  if (EXTERNAL_SCHEME_RE.test(url)) return { kind: 'external', href: url };
  if (FILE_URL_RE.test(url)) return { kind: 'local', target: url };
  if (url.startsWith('#')) return { kind: 'hash', href: url };
  /* Reject unknown/unsafe schemes like javascript:, data:, vbscript:. */
  if (UNSAFE_SCHEME_RE.test(url) && !WINDOWS_DRIVE_RE.test(url)) return null;
  if (url.startsWith('/') || url.startsWith('./') || url.startsWith('../') || url.startsWith('~/')
    || IMAGE_PATH_RE.test(url) || LOCAL_PATH_RE.test(url)) {
    return { kind: 'local', target: url };
  }
  return null;
}

export function anchorFor(rawHref, labelText, titleText = '', image = false) {
  const info = classifyLink(rawHref);
  if (!info) return null;
  const link = el('a');
  if (info.kind === 'local') {
    link.href = '#';
    link.className = 'md-file-link';
    link.dataset.openTarget = info.target;
    link.title = titleText || `Open ${info.target}`;
  } else if (info.kind === 'external') {
    link.href = info.href;
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    if (titleText) link.title = titleText;
  } else {
    link.href = info.href;
    if (titleText) link.title = titleText;
  }
  const remote = info.kind === 'external' && /^https?:\/\//i.test(info.href);
  if ((remote || info.kind === 'local') && (image || IMAGE_PATH_RE.test(rawHref.split(/[?#]/, 1)[0]))) {
    link.dataset.previewImage = 'true';
  }
  link.textContent = labelText || 'View image';
  return link;
}

export async function openExternalTarget(target) {
  if (!target) return;
  try {
    await api('/api/open', {
      method: 'POST',
      body: { target, cwd: state.currentThread?.cwd || '' },
    });
  } catch (err) {
    toast(err.message || `Could not open ${target}`, 'error');
  }
}

export const CODE_KEYWORDS = new Set([
  'async', 'await', 'break', 'case', 'catch', 'chan', 'class', 'const', 'continue',
  'def', 'default', 'defer', 'del', 'elif', 'else', 'enum', 'export', 'extends',
  'fallthrough', 'false', 'finally', 'for', 'from', 'func', 'function', 'go', 'if',
  'import', 'in', 'interface', 'let', 'map', 'match', 'new', 'nil', 'None', 'not',
  'null', 'or', 'package', 'pass', 'private', 'pub', 'public', 'raise', 'range',
  'return', 'select', 'self', 'static', 'struct', 'switch', 'this', 'throw', 'true',
  'True', 'False', 'try', 'type', 'typeof', 'undefined', 'var', 'void', 'while', 'with', 'yield',
]);

const HASH_COMMENT_LANGS = new Set(['py', 'python', 'sh', 'bash', 'zsh', 'shell', 'yaml', 'yml', 'toml', 'rb', 'ruby', 'r']);

/* Zero-dependency syntax highlighter emitting plain text & span nodes only.
   A hand-written scanner keeps it linear on pathological input: an unclosed
   block comment or string no longer makes the engine rescan the rest of the
   file from every candidate position (the old /\/\*[\s\S]*?\*\// was O(N^2)). */
export function highlightCode(code, lang) {
  const frag = document.createDocumentFragment();
  const text = String(code ?? '');
  if (!text) return frag;

  if (lang === 'diff' || lang === 'patch') {
    const lines = text.split('\n');
    lines.forEach((line, i) => {
      if (i) frag.appendChild(document.createTextNode('\n'));
      if (line.startsWith('@@')) frag.appendChild(el('span', 'tok-hunk', line));
      else if (line.startsWith('+') && !line.startsWith('+++')) frag.appendChild(el('span', 'tok-add', line));
      else if (line.startsWith('-') && !line.startsWith('---')) frag.appendChild(el('span', 'tok-del', line));
      else frag.appendChild(document.createTextNode(line));
    });
    return frag;
  }

  const hashLang = HASH_COMMENT_LANGS.has(lang);
  const n = text.length;
  const isWord = (c) => (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c === '_';
  const isDigit = (c) => c >= '0' && c <= '9';

  let last = 0;
  let i = 0;
  const flushText = (end) => {
    if (end > last) frag.appendChild(document.createTextNode(text.slice(last, end)));
  };

  while (i < n) {
    const ch = text[i];
    const next = text[i + 1];

    /* Line comments: // (JS family) and # (hash-comment languages). */
    if ((!hashLang && ch === '/' && next === '/') || (hashLang && ch === '#')) {
      flushText(i);
      let end = i + (ch === '#' ? 1 : 2);
      while (end < n && text[end] !== '\n') end++;
      frag.appendChild(el('span', 'tok-com', text.slice(i, end)));
      i = end;
      last = i;
      continue;
    }

    /* Block comments, scanned once to the closing (or EOF if unclosed). */
    if (!hashLang && ch === '/' && next === '*') {
      flushText(i);
      let end = i + 2;
      while (end < n && !(text[end] === '*' && text[end + 1] === '/')) end++;
      if (end < n) end += 2;
      frag.appendChild(el('span', 'tok-com', text.slice(i, end)));
      i = end;
      last = i;
      continue;
    }

    /* Strings: ' " ` (backtick only in the JS family). */
    if (ch === '"' || ch === "'" || (ch === '`' && !hashLang)) {
      flushText(i);
      let end = i + 1;
      while (end < n) {
        const c = text[end];
        if (c === '\\') { end += 2; continue; }
        if (c === ch) { end++; break; }
        /* Template literals are the only JS string that may span lines. */
        if (c === '\n' && ch !== '`') break;
        end++;
      }
      frag.appendChild(el('span', 'tok-str', text.slice(i, end)));
      i = end;
      last = i;
      continue;
    }

    /* Numbers. */
    if (isDigit(ch)) {
      flushText(i);
      let end = i;
      while (end < n && isDigit(text[end])) end++;
      if (text[end] === '.' && isDigit(text[end + 1])) {
        end++;
        while (end < n && isDigit(text[end])) end++;
      }
      frag.appendChild(el('span', 'tok-num', text.slice(i, end)));
      i = end;
      last = i;
      continue;
    }

    /* Identifiers & keywords. */
    if ((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch === '_') {
      flushText(i);
      let end = i + 1;
      while (end < n && isWord(text[end])) end++;
      const word = text.slice(i, end);
      if (CODE_KEYWORDS.has(word)) frag.appendChild(el('span', 'tok-kw', word));
      else frag.appendChild(document.createTextNode(word));
      i = end;
      last = i;
      continue;
    }

    i++;
  }

  flushText(n);
  return frag;
}

export function codeBlock(code, lang) {
  const wrap = el('div', 'code-block');
  const head = el('div', 'code-head');
  const safeLang = String(lang || 'text').toLowerCase().replace(SAFE_LANG_RE, '') || 'text';
  const toggle = el('button', 'code-wrap');
  toggle.type = 'button';
  toggle.setAttribute('aria-pressed', 'false');
  toggle.setAttribute('aria-label', 'Wrap code');
  toggle.append(svgIcon('wrap'), el('span', '', 'Wrap'));
  toggle.addEventListener('click', () => {
    toggle.setAttribute('aria-pressed', String(wrap.classList.toggle('is-wrapped')));
  });
  const button = el('button', 'code-copy');
  const label = el('span', '', 'Copy');
  button.append(svgIcon('copy'), label);
  button.type = 'button';
  button.setAttribute('aria-label', 'Copy code');
  button.addEventListener('click', () => copyText(code, label));
  head.append(el('span', 'code-lang', safeLang), toggle, button);

  const pre = el('pre');
  const codeEl = el('code', `language-${safeLang}`);
  if (safeLang !== 'text' && safeLang !== 'txt' && safeLang !== 'plain' && String(code).length <= 24000) {
    codeEl.appendChild(highlightCode(code, safeLang));
  } else {
    codeEl.textContent = code;
  }
  // Keep the decorative gutter out of the copied code and cap its size.
  if (code.length <= 24000) {
    const count = code.trimEnd().split('\n').length;
    if (count > 1 && count <= 500) {
      pre.dataset.lines = Array.from({ length: count }, (_, i) => i + 1).join('\n');
    }
  }
  pre.appendChild(codeEl);
  wrap.append(head, pre);
  return wrap;
}

export async function copyText(text, button) {
  let ok = false;
  try {
    await navigator.clipboard.writeText(text);
    ok = true;
  } catch {
    try {
      const area = el('textarea');
      area.value = text;
      area.setAttribute('readonly', '');
      area.style.position = 'fixed';
      area.style.opacity = '0';
      document.body.appendChild(area);
      area.select();
      ok = document.execCommand('copy');
      area.remove();
    } catch { ok = false; }
  }
  if (!ok || button.classList.contains('is-copied')) return;
  const previous = button.textContent;
  button.textContent = 'Copied';
  button.classList.add('is-copied');
  setTimeout(() => {
    button.textContent = previous;
    button.classList.remove('is-copied');
  }, 1400);
}

/* Find the closing occurrence of `marker` starting at `from`, skipping
   escaped characters and backtick code spans so a delimiter inside
   `\`code\`` is never mistaken for the real closer. */
export function findInlineClose(text, marker, from) {
  const ch = marker[0];
  let i = from;
  while (i < text.length) {
    const c = text[i];
    if (c === '\\' && i + 1 < text.length && ESCAPABLE.has(text[i + 1])) {
      i += 2;
      continue;
    }
    if (c === '`') {
      let run = 1;
      while (text[i + run] === '`') run++;
      const closeStr = run === 1 ? '`' : '`'.repeat(run);
      const close = text.indexOf(closeStr, i + run);
      if (close > i + run) {
        i = close + run;
        continue;
      }
      i += run;
      continue;
    }
    if (text.startsWith(marker, i)) {
      /* Intraword underscores (snake_case) are neither openers nor closers. */
      if (ch === '_') {
        const prev = i > 0 ? text[i - 1] : '';
        const next = text[i + marker.length] || '';
        if (WORD_CHAR_RE.test(prev) && WORD_CHAR_RE.test(next)) {
          i += marker.length;
          continue;
        }
      }
      return i;
    }
    i++;
  }
  return -1;
}

/* Parse `[label](dest "title")` starting at `start`, balancing parentheses in
   the destination so Wikipedia-style `Foo_(bar)` URLs survive intact. Returns
   null when the text at `start` is not a well-formed link. */
export const MAX_LINK_LABEL = 512;

export const MAX_LINK_DEST = 1024;

export const MAX_LINK_TITLE = 256;

export function parseLink(text, start) {
  if (text[start] !== '[') return null;
  let i = start + 1;
  let label = '';
  while (i < text.length && text[i] !== ']' && text[i] !== '\n' && label.length < MAX_LINK_LABEL) {
    label += text[i];
    i++;
  }
  if (text[i] !== ']' || (!label && text[start - 1] !== '!')) return null;
  i++;
  if (text[i] !== '(') return null;
  i++;

  while (i < text.length && WHITESPACE_RE.test(text[i])) i++;
  let href = '';
  if (text[i] === '<') {
    let end = i + 1;
    const limit = Math.min(text.length, end + MAX_LINK_DEST);
    while (end < limit && text[end] !== '>') end++;
    if (text[end] !== '>') return null;
    href = text.slice(i + 1, end);
    i = end + 1;
  } else {
    let depth = 0;
    let length = 0;
    while (i < text.length && length < MAX_LINK_DEST) {
      const c = text[i];
      if (c === ')') {
        if (depth === 0) break;
        depth--;
      } else if (c === '(') {
        depth++;
      } else if (c === ' ' || c === '\t' || c === '\n') {
        break;
      }
      href += c;
      length++;
      i++;
    }
    if (length >= MAX_LINK_DEST) return null;
  }

  while (i < text.length && (text[i] === ' ' || text[i] === '\t')) i++;
  let title = '';
  if (text[i] === '"' || text[i] === "'") {
    const q = text[i];
    let end = i + 1;
    const limit = Math.min(text.length, end + MAX_LINK_TITLE);
    while (end < limit && text[end] !== q) end++;
    if (text[end] === q) {
      title = text.slice(i + 1, end);
      i = end + 1;
    }
  }
  while (i < text.length && (text[i] === ' ' || text[i] === '\t')) i++;
  if (text[i] !== ')') return null;

  return { label, href, title, length: i - start + 1 };
}

export function renderInline(parent, text) {
  let index = 0;
  let buffer = '';
  const out = document.createDocumentFragment();
  const flush = () => {
    if (buffer) {
      out.appendChild(document.createTextNode(buffer));
      buffer = '';
    }
  };

  while (index < text.length) {
    const ch = text[index];

    if (ch === '\\' && index + 1 < text.length && ESCAPABLE.has(text[index + 1])) {
      buffer += text[index + 1];
      index += 2;
      continue;
    }

    if (ch === '`') {
      let run = 1;
      while (text[index + run] === '`') run++;
      const closeStr = run === 1 ? '`' : '`'.repeat(run);
      const close = text.indexOf(closeStr, index + run);
      if (close > index + run) {
        flush();
        out.appendChild(el('code', 'inline-code', text.slice(index + run, close).replace(INLINE_CODE_TRIM_RE, '')));
        index = close + run;
        continue;
      }
      /* No matching run: the whole opener is literal. Advancing by the run
         (not one char) keeps runs of unmatched backticks linear. */
      buffer += text.slice(index, index + run);
      index += run;
      continue;
    }

    if (ch === '*' || ch === '_' || ch === '~') {
      const doubled = text[index + 1] === ch;
      const tripled = ch !== '~' && doubled && text[index + 2] === ch;
      if (ch === '~' && !doubled) {
        buffer += ch;
        index++;
        continue;
      }
      if (ch === '_' && index > 0 && WORD_CHAR_RE.test(text[index - 1] || '') && WORD_CHAR_RE.test(text[index + 1] || '')) {
        buffer += ch;
        index++;
        continue;
      }
      const markerLength = tripled ? 3 : (doubled ? 2 : 1);
      const innerStart = index + markerLength;
      const afterOpen = text[innerStart] || '';
      if (!afterOpen || WHITESPACE_RE.test(afterOpen)) {
        buffer += ch;
        index++;
        continue;
      }
      const marker = ch.repeat(markerLength);
      const close = findInlineClose(text, marker, innerStart);
      if (close < 0) {
        buffer += ch;
        index++;
        continue;
      }
      const inner = text.slice(innerStart, close);
      if (!inner.trim()) {
        buffer += ch;
        index++;
        continue;
      }
      flush();
      if (tripled) {
        const em = el('em');
        renderInline(em, inner);
        const strong = el('strong');
        strong.appendChild(em);
        out.appendChild(strong);
      } else {
        const node = doubled ? el(ch === '~' ? 'del' : 'strong') : el('em');
        renderInline(node, inner);
        out.appendChild(node);
      }
      index = close + markerLength;
      continue;
    }

    const image = ch === '!' && text[index + 1] === '[';
    if (ch === '[' || image) {
      const link = parseLink(text, index + Number(image));
      if (link) {
        const anchor = anchorFor(link.href, link.label, link.title, image);
        if (anchor) {
          flush();
          out.appendChild(anchor);
          index += link.length + Number(image);
          continue;
        }
      }
      buffer += ch;
      index++;
      continue;
    }

    if (ch === '<') {
      AUTOLINK_STICKY_RE.lastIndex = index;
      const match = AUTOLINK_STICKY_RE.exec(text);
      if (match) {
        const link = anchorFor(match[1], match[1].replace(MAILTO_PREFIX_RE, ''));
        if (link) {
          flush();
          out.appendChild(link);
          index += match[0].length;
          continue;
        }
      }
    }

    if ((ch === 'h' || ch === 'H') && (index === 0 || !WORD_CHAR_CLASS_RE.test(text[index - 1]))) {
      BARE_URL_STICKY_RE.lastIndex = index;
      const match = BARE_URL_STICKY_RE.exec(text);
      if (match) {
        let url = match[0];
        while (TRAILING_URL_PUNCT_RE.test(url)) url = url.slice(0, -1);
        const link = anchorFor(url, url);
        if (link) {
          flush();
          out.appendChild(link);
          index += url.length;
          continue;
        }
      }
    }

    buffer += ch;
    index++;
  }
  flush();
  parent.appendChild(out);
}

export function renderListBlock(lines, startIndex, depth = 0) {
  const first = LIST_ITEM_RE.exec(lines[startIndex]);
  const baseIndent = first[1].replace(TAB_RE, '  ').length;
  const ordered = Boolean(first[3]);
  const list = el(ordered ? 'ol' : 'ul', 'md-list');
  if (ordered && Number(first[3]) > 1) list.start = Number(first[3]);

  let index = startIndex;
  while (index < lines.length) {
    const match = LIST_ITEM_RE.exec(lines[index]);
    if (!match) break;
    const indent = match[1].replace(TAB_RE, '  ').length;
    const itemOrdered = Boolean(match[3]);
    if (indent < baseIndent) break;
    if (indent > baseIndent) {
      if (depth >= MAX_MD_DEPTH) {
        const li = el('li');
        renderInline(li, match[4]);
        list.appendChild(li);
        index++;
        continue;
      }
      const parentLi = list.lastElementChild;
      const nested = renderListBlock(lines, index, depth + 1);
      if (parentLi) parentLi.appendChild(nested.node);
      else list.appendChild(nested.node);
      index = nested.nextIndex;
      continue;
    }
    if (itemOrdered !== ordered) break;

    const li = el('li');
    const content = match[4];
    const task = !ordered ? TASK_RE.exec(content) : null;
    if (task) {
      li.className = 'md-task-item';
      const box = el('input', 'md-task-box');
      box.type = 'checkbox';
      box.disabled = true;
      box.checked = task[1].toLowerCase() === 'x';
      const label = el('span');
      renderInline(label, task[2]);
      li.append(box, label);
    } else {
      renderInline(li, content);
    }
    list.appendChild(li);
    index++;
  }
  return { node: list, nextIndex: index };
}

export function renderTableBlock(lines, startIndex) {
  const headers = splitTableRow(lines[startIndex]);
  const aligns = tableAlignments(lines[startIndex + 1]);
  const wrap = el('div', 'md-table-wrap');
  const table = el('table', 'md-table');

  const thead = el('thead');
  const headRow = el('tr');
  const headCells = document.createDocumentFragment();
  headers.forEach((cell, col) => {
    const th = el('th');
    if (aligns[col] && aligns[col] !== 'left') th.style.textAlign = aligns[col];
    renderInline(th, cell);
    headCells.appendChild(th);
  });
  headRow.appendChild(headCells);
  thead.appendChild(headRow);
  table.appendChild(thead);

  const tbody = el('tbody');
  const bodyRows = document.createDocumentFragment();
  let index = startIndex + 2;
  while (index < lines.length && lines[index].trim() && lines[index].includes('|')) {
    if (FENCE_RE.test(lines[index])) break;
    const cells = splitTableRow(lines[index]);
    const tr = el('tr');
    const rowCells = document.createDocumentFragment();
    for (let col = 0; col < headers.length; col++) {
      const td = el('td');
      if (aligns[col] && aligns[col] !== 'left') td.style.textAlign = aligns[col];
      renderInline(td, cells[col] || '');
      rowCells.appendChild(td);
    }
    tr.appendChild(rowCells);
    bodyRows.appendChild(tr);
    index++;
  }
  tbody.appendChild(bodyRows);
  if (tbody.children.length) table.appendChild(tbody);
  wrap.appendChild(table);
  return { node: wrap, nextIndex: index };
}

/* Extract the language token from a fenced code block info string. Accepts an
   arbitrary info string (`ts title="app.ts"`, `{.python}`) and returns the
   first whitespace-delimited token with quotes/braces stripped. */
export function fenceLang(info) {
  const token = String(info || '').trim().split(FENCE_LANG_SPACE_RE)[0] || '';
  let lang = token.replace(FENCE_LANG_QUOTES_RE, '');
  const cls = FENCE_LANG_BRACE_RE.exec(lang);
  if (cls) lang = cls[1];
  return lang;
}

/* Walk top-level markdown blocks exactly like renderMarkdown so streaming
   renders can keep completed blocks in the DOM and only re-render the trailing
   active block. Returns the text before the last block and the last block. */
function markdownListBlockEnd(lines, startIndex, depth = 0) {
  const first = LIST_ITEM_RE.exec(lines[startIndex]);
  if (!first) return startIndex + 1;
  const baseIndent = first[1].replace(TAB_RE, '  ').length;
  const ordered = Boolean(first[3]);
  let index = startIndex;
  while (index < lines.length) {
    const match = LIST_ITEM_RE.exec(lines[index]);
    if (!match) break;
    const indent = match[1].replace(TAB_RE, '  ').length;
    const itemOrdered = Boolean(match[3]);
    if (indent < baseIndent) break;
    if (indent > baseIndent) {
      if (depth >= MAX_MD_DEPTH) {
        index++;
        continue;
      }
      index = markdownListBlockEnd(lines, index, depth + 1);
      continue;
    }
    if (itemOrdered !== ordered) break;
    index++;
  }
  return index;
}

export function markdownBlockEnd(lines, startIndex) {
  const line = lines[startIndex];
  const fence = FENCE_RE.exec(line);
  if (fence) {
    const marker = fence[1][0];
    const minLength = fence[1].length;
    let index = startIndex + 1;
    while (index < lines.length) {
      const close = FENCE_CLOSE_RE.exec(lines[index]);
      if (close && close[1][0] === marker && close[1].length >= minLength) return index + 1;
      index++;
    }
    return index;
  }
  if (HEADING_RE.test(line) || HR_RE.test(line)) return startIndex + 1;
  if (isTableStart(lines, startIndex)) {
    let index = startIndex + 2;
    while (index < lines.length && lines[index].trim() && lines[index].includes('|')) {
      if (FENCE_RE.test(lines[index])) break;
      index++;
    }
    return index;
  }
  if (LIST_ITEM_RE.test(line)) return markdownListBlockEnd(lines, startIndex, 0);
  if (QUOTE_RE.test(line)) {
    let index = startIndex;
    while (index < lines.length && QUOTE_RE.test(lines[index])) index++;
    return index;
  }
  let index = startIndex;
  while (index < lines.length && lines[index].trim() && !isBlockStart(lines, index)) index++;
  return index > startIndex ? index : startIndex + 1;
}

export function splitMarkdownText(text) {
  const source = String(text ?? '').replace(CRLF_RE, '\n');
  const lines = source.split('\n');
  let index = 0;
  let lastStart = -1;

  while (index < lines.length) {
    if (!lines[index].trim()) {
      index++;
      continue;
    }
    lastStart = index;
    index = markdownBlockEnd(lines, index);
  }

  if (lastStart < 0) return { complete: '', tail: source };
  return {
    complete: lines.slice(0, lastStart).join('\n'),
    tail: lines.slice(lastStart).join('\n'),
  };
}

export function renderMarkdown(text, depth = 0) {
  const fragment = document.createDocumentFragment();
  const lines = String(text ?? '').replace(CRLF_RE, '\n').split('\n');
  let index = 0;

  while (index < lines.length) {
    const line = lines[index];

    if (!line.trim()) {
      index++;
      continue;
    }

    const fence = FENCE_RE.exec(line);
    if (fence) {
      const marker = fence[1][0];
      const minLength = fence[1].length;
      const body = [];
      index++;
      while (index < lines.length) {
        const close = FENCE_CLOSE_RE.exec(lines[index]);
        if (close && close[1][0] === marker && close[1].length >= minLength) {
          index++;
          break;
        }
        body.push(lines[index]);
        index++;
      }
      fragment.appendChild(codeBlock(body.join('\n'), fenceLang(fence[2])));
      continue;
    }

    const heading = parseHeading(line);
    if (heading) {
      const level = Math.min(heading.level, 4);
      const node = el(`h${level}`);
      renderInline(node, heading.text);
      fragment.appendChild(node);
      index++;
      continue;
    }

    if (HR_RE.test(line)) {
      fragment.appendChild(el('hr'));
      index++;
      continue;
    }

    if (isTableStart(lines, index)) {
      const tbl = renderTableBlock(lines, index);
      fragment.appendChild(tbl.node);
      index = tbl.nextIndex;
      continue;
    }

    if (LIST_ITEM_RE.test(line)) {
      const lst = renderListBlock(lines, index, depth);
      fragment.appendChild(lst.node);
      index = lst.nextIndex;
      continue;
    }

    if (QUOTE_RE.test(line)) {
      const quoted = [];
      while (index < lines.length) {
        const quote = QUOTE_RE.exec(lines[index]);
        if (!quote) break;
        quoted.push(quote[1]);
        index++;
      }
      const box = el('blockquote');
      if (depth >= MAX_MD_DEPTH) {
        const p = el('p', 'md-p');
        renderInline(p, quoted.join('\n'));
        box.appendChild(p);
      } else {
        box.appendChild(renderMarkdown(quoted.join('\n'), depth + 1));
      }
      fragment.appendChild(box);
      continue;
    }

    const paragraph = [];
    while (index < lines.length && lines[index].trim() && !isBlockStart(lines, index)) {
      paragraph.push(lines[index].trim());
      index++;
    }
    if (!paragraph.length) {
      index++;
      continue;
    }
    const p = el('p', 'md-p');
    paragraph.forEach((chunk, i) => {
      if (i) p.appendChild(document.createElement('br'));
      renderInline(p, chunk);
    });
    fragment.appendChild(p);
  }

  return fragment;
}

export function renderMarkdownInto(container, text) {
  container.replaceChildren(renderMarkdown(text));
}
