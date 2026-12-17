/* Minimal DOM shim that loads the real web/js/*.js modules in Node so
   pure-ish UI helpers can be smoke-tested without a browser or a build step.

   The modules are native ES modules, but this harness concatenates them in
   dependency order inside one VM context: stripping the import/export syntax
   keeps every module's top-level declarations in a single shared scope, which
   is exactly what the browser's live bindings provide at runtime.

   Usage:
     import { loadApp, textOf } from './harness.mjs';
     const app = loadApp();
     app.renderMarkdown('**hi**'); */

import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = dirname(fileURLToPath(import.meta.url));
/* Topological order: dependencies first. Must stay in lockstep with the real
   /js/main.js import graph. */
export const MODULE_ORDER = ['state', 'logo', 'notify', 'api', 'mobile', 'normalize', 'usage', 'models', 'live', 'streams', 'markdown', 'timeline', 'tools', 'subagents', 'sidebar', 'model-picker', 'mentions', 'commands', 'questions', 'composer', 'queue', 'draft', 'drawers', 'git-menu', 'main'];

function readModules() {
  const chunks = MODULE_ORDER.map((name) => (
    readFileSync(join(here, '..', 'js', `${name}.js`), 'utf8')
  ));
  return chunks.join('\n')
    .replace(/^import\b[^\n]*\n/gm, '')
    .replace(/^export\s+/gm, '');
}

const SOURCE = readModules();

class ClassList {
  constructor(node) {
    this.node = node;
  }

  add(...names) {
    const set = new Set(this.node.className.split(/\s+/).filter(Boolean));
    for (const name of names) if (name) set.add(name);
    this.node.className = [...set].join(' ');
  }

  remove(...names) {
    const drop = new Set(names);
    this.node.className = this.node.className
      .split(/\s+/)
      .filter((name) => name && !drop.has(name))
      .join(' ');
  }

  contains(name) {
    return this.node.className.split(/\s+/).includes(name);
  }

  toggle(name, force) {
    const on = force === undefined ? !this.contains(name) : Boolean(force);
    if (on) this.add(name);
    else this.remove(name);
    return on;
  }
}

class FakeNode {
  constructor(tagName = '', ownerDocument = null) {
    this.tagName = String(tagName || '').toUpperCase();
    this.ownerDocument = ownerDocument;
    this.childNodes = [];
    this.parentNode = null;
    this.attributes = {};
    this.className = '';
    this.style = {};
    this.dataset = {};
    this.classList = new ClassList(this);
    this._text = '';
    this._listeners = new Map();
  }

  get children() {
    return this.childNodes.filter((node) => node instanceof FakeNode && node.tagName);
  }

  get lastElementChild() {
    return this.children[this.children.length - 1] || null;
  }

  get textContent() {
    if (this._text) return this._text;
    return this.childNodes.map((node) => node.textContent || '').join('');
  }

  set textContent(value) {
    this.childNodes = [];
    this._text = String(value ?? '');
  }

  appendChild(node) {
    if (!node) return node;
    if (node.isFragment) {
      for (const child of [...node.childNodes]) this.appendChild(child);
      node.childNodes = [];
      return node;
    }
    if (node.parentNode) node.parentNode.removeChild(node);
    node.parentNode = this;
    this._text = '';
    this.childNodes.push(node);
    return node;
  }

  append(...nodes) {
    for (const node of nodes) {
      if (node === null || node === undefined) continue;
      this.appendChild(typeof node === 'string' ? this.ownerDocument.createTextNode(node) : node);
    }
  }

  insertBefore(node, reference) {
    if (node.isFragment) {
      for (const child of [...node.childNodes]) this.insertBefore(child, reference);
      return node;
    }
    if (!reference) return this.appendChild(node);
    const idx = this.childNodes.indexOf(reference);
    if (idx < 0) return this.appendChild(node);
    if (node.parentNode) node.parentNode.removeChild(node);
    node.parentNode = this;
    this._text = '';
    this.childNodes.splice(idx, 0, node);
    return node;
  }

  replaceChildren(...nodes) {
    this.childNodes = [];
    this._text = '';
    this.append(...nodes);
  }

  removeChild(node) {
    const idx = this.childNodes.indexOf(node);
    if (idx >= 0) this.childNodes.splice(idx, 1);
    node.parentNode = null;
    return node;
  }

  remove() {
    if (this.parentNode) this.parentNode.removeChild(this);
  }

  setAttribute(name, value) {
    this.attributes[name] = String(value);
    if (name === 'id') this.id = String(value);
    if (name === 'class') this.className = String(value);
  }

  getAttribute(name) {
    return Object.prototype.hasOwnProperty.call(this.attributes, name) ? this.attributes[name] : null;
  }

  removeAttribute(name) {
    delete this.attributes[name];
  }

  addEventListener(type, handler) {
    if (!this._listeners.has(type)) this._listeners.set(type, new Set());
    this._listeners.get(type).add(handler);
  }

  removeEventListener(type, handler) {
    this._listeners.get(type)?.delete(handler);
  }

  dispatch(type, event = {}) {
    for (const handler of this._listeners.get(type) || []) handler({ target: this, ...event });
  }

  matches(selector) {
    const [tag, ...classes] = String(selector).split('.');
    if (tag && tag !== '*' && this.tagName !== tag.toUpperCase()) return false;
    return classes.every((name) => this.classList.contains(name));
  }

  querySelectorAll(selector) {
    const out = [];
    const walk = (node) => {
      for (const child of node.children) {
        if (child.matches(selector)) out.push(child);
        walk(child);
      }
    };
    walk(this);
    return out;
  }

  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }

  scrollIntoView() {}

  focus() {}

  select() {}

  setRangeText(replacement, start, end, selectionMode = 'preserve') {
    const value = String(this.value ?? '');
    const from = start === undefined ? (this.selectionStart ?? 0) : start;
    const to = end === undefined ? (this.selectionEnd ?? from) : end;
    this.value = value.slice(0, from) + String(replacement ?? '') + value.slice(to);
    const caret = from + String(replacement ?? '').length;
    if (selectionMode === 'end' || selectionMode === 'select' || this.selectionStart !== undefined) {
      this.selectionStart = caret;
      this.selectionEnd = caret;
    }
  }

  setSelectionRange(start, end) {
    this.selectionStart = start;
    this.selectionEnd = end;
  }

  dispatchEvent(event) {
    this.dispatch(event?.type || '', event || {});
    return true;
  }

  cloneNode() {
    throw new Error('cloneNode is not implemented by the test shim');
  }
}

class FakeFragment extends FakeNode {
  constructor(ownerDocument) {
    super('', ownerDocument);
    this.isFragment = true;
  }
}

function makeDocument() {
  const doc = {
    createElement: (tag) => new FakeNode(tag, doc),
    createElementNS: (_ns, tag) => new FakeNode(tag, doc),
    createTextNode: (text) => {
      const node = new FakeNode('', doc);
      node._text = String(text ?? '');
      return node;
    },
    createDocumentFragment: () => new FakeFragment(doc),
    getElementById: () => null,
    querySelector: () => null,
    querySelectorAll: () => [],
    addEventListener() {},
    removeEventListener() {},
    body: null,
  };
  doc.body = doc.createElement('body');
  return doc;
}

/* Collect the text of a rendered subtree, ignoring whitespace-only nodes. */
export function textOf(node) {
  if (!node) return '';
  if (node instanceof FakeFragment) return node.childNodes.map(textOf).join('');
  if (!node.childNodes?.length) return node.textContent || '';
  return node.childNodes.map((child) => (child.tagName ? textOf(child) : child.textContent || '')).join('');
}

/* Render the real web/js modules and expose the helpers tests care about. The
   final boot() call is stripped: it needs the full DOM and a live server. */
export function loadApp() {
  const trimmed = SOURCE.replace(/boot\(\)\.catch\(\(err\) => \{[\s\S]*$/, '');
  if (trimmed === SOURCE) throw new Error('harness: could not strip boot() from web/js/main.js');

  const document = makeDocument();
  const storage = new Map();
  const localStorage = {
    getItem: (key) => (storage.has(key) ? storage.get(key) : null),
    setItem: (key, value) => storage.set(key, String(value)),
    removeItem: (key) => storage.delete(key),
    get length() { return storage.size; },
    key: (i) => [...storage.keys()][i] ?? null,
  };
  const timers = [];
  const location = { hash: '', pathname: '/', search: '' };
  const history = {
    replaceState(_state, _title, url) {
      if (typeof url !== 'string') return;
      try {
        const parsed = new URL(url, 'http://localhost');
        location.pathname = parsed.pathname;
        location.search = parsed.search;
        location.hash = parsed.hash;
      } catch { /* ignore */ }
    },
    pushState() {},
  };
  const window = {
    addEventListener() {},
    matchMedia: () => ({ matches: false, addEventListener() {} }),
    location,
    history,
  };

  const sandbox = {
    document,
    window,
    location,
    history,
    localStorage,
    navigator: { platform: '', userAgent: '' },
    console,
    URL,
    URLSearchParams,
    Intl,
    TextEncoder,
    TextDecoder,
    EventSource: class {},
    Event: class {
      constructor(type, init) {
        this.type = type;
        Object.assign(this, init || {});
      }
    },
    requestAnimationFrame: (fn) => { timers.push(fn); return timers.length; },
    cancelAnimationFrame: () => {},
    setTimeout: (fn) => { timers.push(fn); return timers.length; },
    clearTimeout: () => {},
    setInterval: () => 0,
    clearInterval: () => {},
    confirm: () => false,
    alert: () => {},
    fetch: () => Promise.reject(new Error('network is disabled in tests')),
  };
  sandbox.globalThis = sandbox;
  sandbox.window.document = document;

  const exposure = [
    'submittedMentions', 'storeMentions', 'mentionGroups', 'resolveMentionQuery', 'parseMentionQuery', 'updateMentions', 'handleMentionKey', 'closeMentions', 'cycleEffort', 'loadPrefs', 'handlePromptKey', 'isNewThreadShortcut', 'isEditableTarget', 'NEW_THREAD_HINT', 'renderMarkdown', 'renderMarkdownInto', 'renderInline', 'renderListBlock',
    'splitTableRow', 'highlightCode', 'codeBlock', 'shouldHighlightLine',
    'splitMarkdownText', 'renderMarkdownIncremental', 'createStreamMarkdownCache',
    'appendTurnText', 'scheduleTurnRender', 'finishTurn', 'disposeTurn', 'flushTurnThought',
    'seedLiveTurn', 'patchLiveTurn', 'flushTextBoundary',
    'reconnectActiveStreams', 'openThreadStream', 'closeThreadStream', 'handleStreamEvent',
    'STREAM_STALE_MS', 'STREAM_RESUME_STALE_MS',
    'flushDraft', 'flushDrafts', 'initSidebarHints', 'refreshOpenSubagentLive', 'renderLiveInline',
    'renderCodeViewer', 'codeViewer', 'activateCodeTab', 'closeCodeTab', 'activeCodeTab',
    'closeCodeViewer', 'openCodeTarget', 'reconcileLiveTurn', 'resyncThread', 'appendUserMessage', 'applyUserMessageEvent', 'attachEditButton', 'beginTurn', 'clearPendingUserEchoes', 'adoptServerAttachments',
    'prettifyModelId', 'modelGroups', 'normalizeModels', 'modelEffortBadge', 'groupDefaultModel', 'resolveModels', 'loadModels', 'modelsWantedByHealth', 'newLiveTurn', 'liveTurnFromSnapshot',
    'mergeLiveTurn', 'upsertLiveTool', 'upsertLiveSub', 'applyLiveEvent',
    'alignTextDelta', 'isFinalToolStatus', 'isStaleTurnEvent', 'liveHasContent',
    'pruneThreadState', 'state', 'normalizeQueueState', 'normalizeQueuedItems',
    'DRAFT_PREFIX', 'MAX_DRAFT_CHARS', 'draftKey', 'setDraft', 'getDraft', 'discardNewThreadDraft',
    'historyFragment', 'normalizeThreadDetail', 'renderQueueBar', 'normalizeAttachment', 'normalizeAttachments',
    'normalizeMessage', 'normalizeActiveTool', 'normalizeActiveSubagent', 'normalizeActiveTurn',
    'mergeActiveTools', 'mergedSubagentsFor', 'runningSubagentsFor', 'createSubagentCard',
    'applySubagentCardState', 'renderSubagentToolList', 'finishAgentPane', 'refreshOpenSubagentLive',
    'handleSubagentUpdate', 'handleBackgroundStreamEvent', 'routeStreamEvent',
    'formatToolLabel', 'extractChoiceOptions',
    'openThreadMenu', 'closeThreadMenu', 'migrateLegacyStorage',
    'normalizeUsageSummary', 'normalizeQuotaWindow', 'normalizeQuotaBudget', 'normalizeQuotaInfo',
    'quotaMeterState', 'formatResetCountdown', 'effectiveQuotaWindow', 'formatQuotaAge',
    'safeHttpUrl', 'buildUsageQuotaBlock', 'buildUsageOverviewSection',
    'buildUsageQuotasSection', 'usageWarning', 'loadUsage',
    'normalizeProjects', 'projectsFromThreads', 'threadRow', 'renderThreads', 'syncRunningFromList', 'renderSubagentBar', 'toggleAgentDrawer', 'filterThreads', 'setThreadQuery', 'toggleResolveThread', 'dom',
    'draftSelection', 'openDraftThread', 'closeDraft', 'discardDraft', 'renderDraftBar', 'renderDraftState',
    'setDraftCwd', 'setDraftWorktree', 'setDraftBranch', 'openDraftFolderPop', 'closeDraftFolderPop', 'draftFolderOpen',
    'recentFolders', 'renderDraftProjects',
    'activitySummary', 'foldActivity', 'updateJumpButton', 'el', 'friendlyError',
    'providerLabel', 'modelLabel', 'renderMessage', 'renderMessages', 'messageEditingBlocked', 'syncMessageEditState', 'syncGitMenu', 'toggleGitMenu', 'closeGitMenu', 'syncSettingsGitModel', 'handleSettingsGitModelChange', 'refreshDiffBadge', 'renderDiff', 'loadDiff', 'renderWorktreeMissingBanner', 'renderCheckpoint', 'renderTopbarMeta', 'modelRow', 'activeGroupEffort',
    'createAssistantTurn', 'appendTurnThought', 'handleToolStart', 'handleToolEnd', 'summarizeTools', 'renderPersistedToolGroup',
    'NATIVE_COMMANDS', 'isSupportedCommand', 'filterCommands',
    'notificationsEnabled', 'pendingAttentionCount', 'attentionTitle', 'refreshAttention',
    'renderNotifyButton', 'toggleNotifications', 'toggleSettingsPop', 'closeSettingsPop', 'setConn',
    'normalizeThread', 'normalizeThreads',
    'handleQuestionEvent', 'playChime', 'notifyQuestion', 'shouldNotifyTurn', 'notifyTurnFinished', 'isSubagentThread', 'hasPendingQueuedWork',
    'logoMark', 'renderEmptyState', 'sortProjectsByActivity', 'tildePath', 'projectCard', 'changeModel', 'refreshHandoffPreview', 'renderHandoffPreview', 'toggleHandoffText', 'handoffSummary',
    'sendMessage',
    'parsePairHash', 'parseTokenHash', 'handleInitialPairing', 'registerServiceWorker', 'initMobileViewport',
    'renderMobileModal', 'refreshMobileStatus', 'openMobileModal', 'closeMobileModal', 'getMobileCopyUrl',
    'enableMobileMode', 'disableMobileMode', 'refreshPairingCode', 'bindMobileModal',
  ];
  const trailer = `\n;globalThis.__testApp = { ${exposure.join(', ')} };\n`;

  vm.createContext(sandbox);
  vm.runInContext(trimmed + trailer, sandbox, { filename: 'web/js/main.js' });

  return {
    ...sandbox.__testApp,
    setFetch: (fn) => { sandbox.fetch = fn; },
    document,
    window,
    localStorage,
    location,
    history,
    flushTimers: () => {
      while (timers.length) timers.shift()();
    },
  };
}

export { FakeNode, FakeFragment };
