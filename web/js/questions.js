/* acp-connector web UI — questions module. Native ES module, zero build step. */
import { dom, el, isNearBottom, scrollToBottom, state, toast, runtime } from './state.js';
import { api } from './api.js';
import { normalizePendingQuestion } from './normalize.js';
import { renderThreads } from './sidebar.js';
import { isThreadRunning } from './main.js';
import { notifyQuestion, refreshAttention } from './notify.js';
import { sendMessage } from './composer.js';

export function currentPendingQuestion() {
  if (!state.currentThreadId) return null;
  return state.pendingQuestions.get(state.currentThreadId) || null;
}

function updateSubmitButton() {
  if (!dom.submitQuestionBtn) return;
  const blocks = [...dom.questionBody.querySelectorAll('.question-block')];
  dom.submitQuestionBtn.disabled = runtime.questionSubmitting || !blocks.length ||
    blocks.some((block) => !block.querySelector('.is-selected') && !block.querySelector('.question-other').value.trim());
}

export function renderQuestionModal() {
  if (!dom.questionOverlay || !dom.questionBody) return;
  const pending = currentPendingQuestion();
  if (!pending || !Array.isArray(pending.questions) || !pending.questions.length) {
    dom.questionOverlay.hidden = true;
    dom.questionBody.replaceChildren();
    return;
  }

  dom.questionBody.replaceChildren();

  for (const item of pending.questions) {
    const block = el('div', 'question-block');
    block.appendChild(el('div', 'question-prompt', item.question || 'Choose an option'));

    const optionsWrap = el('div', 'question-options');
    const options = Array.isArray(item.options) ? item.options : [];
    for (const [index, option] of options.entries()) {
      const value = String(option);
      const btn = el('button', 'question-opt');
      btn.type = 'button';
      btn.dataset.value = value;
      btn.appendChild(el('span', 'question-opt-num', String(index + 1)));
      btn.appendChild(el('span', 'question-opt-text', value));
      btn.addEventListener('click', () => {
        const selected = btn.classList.contains('is-selected');
        if (!item.isMultiSelect) {
          for (const child of optionsWrap.children) child.classList.remove('is-selected');
          if (!selected) btn.classList.add('is-selected');
        } else {
          btn.classList.toggle('is-selected', !selected);
        }
        const other = block.querySelector('.question-other');
        if (other && optionsWrap.querySelector('.is-selected')) other.value = '';
        updateSubmitButton();
      });
      optionsWrap.appendChild(btn);
    }
    block.appendChild(optionsWrap);

    const other = el('input', 'question-other');
    other.type = 'text';
    other.placeholder = 'Or type a custom answer…';
    other.addEventListener('input', () => {
      if (other.value.trim()) {
        for (const child of optionsWrap.children) child.classList.remove('is-selected');
      }
      updateSubmitButton();
    });
    block.appendChild(other);
    dom.questionBody.appendChild(block);
  }

  updateSubmitButton();
  dom.questionOverlay.hidden = false;
}

export async function submitQuestion() {
  const threadId = state.currentThreadId;
  const pending = currentPendingQuestion();
  if (!threadId || !pending || runtime.questionSubmitting) return;

  const blocks = [...dom.questionBody.querySelectorAll('.question-block')];
  const answers = [];
  for (const [index, block] of blocks.entries()) {
    const item = pending.questions[index] || {};
    const selected = [...block.querySelectorAll('.question-opt.is-selected')]
      .map((node) => node.dataset.value || '')
      .filter(Boolean);
    const otherInput = block.querySelector('.question-other');
    const other = otherInput ? otherInput.value.trim() : '';
    if (!selected.length && !other) {
      return;
    }
    answers.push({ question: item.question || '', selected, other });
  }
  if (!answers.length) return;
  await answerQuestion(threadId, pending.id, { answers, cancelled: false });
}

/* Keyboard control for ask_question: digits pick options unless the custom
   answer field has focus, Enter submits, Escape dismisses. */
export function handleQuestionKey(event) {
  const overlay = dom.questionOverlay;
  if (!overlay || overlay.hidden || event.isComposing) return false;
  if (event.key === 'Escape') {
    event.preventDefault();
    cancelQuestion();
    return true;
  }
  const target = event.target;
  const inOther = Boolean(target?.classList?.contains?.('question-other'));
  if (event.key === 'Enter' && !event.shiftKey) {
    event.preventDefault();
    submitQuestion();
    return true;
  }
  if (inOther || !/^[1-9]$/.test(event.key || '')) return false;
  const tag = String(target?.tagName || '').toLowerCase();
  if (tag === 'input' || tag === 'textarea' || tag === 'select') return false;
  const block = target?.closest?.('.question-block')
    || dom.questionBody?.querySelector('.question-block');
  if (!block) return false;
  const option = block.querySelectorAll('.question-opt')[Number(event.key) - 1];
  if (!option) return false;
  event.preventDefault();
  option.click();
  option.focus?.();
  return true;
}

export function cancelQuestion() {
  const threadId = state.currentThreadId;
  const pending = currentPendingQuestion();
  if (!threadId || !pending) {
    if (dom.questionOverlay) dom.questionOverlay.hidden = true;
    return;
  }
  answerQuestion(threadId, pending.id, { cancelled: true });
}

export async function answerQuestion(threadId, qid, payload) {
  if (runtime.questionSubmitting) return;
  runtime.questionSubmitting = true;
  if (dom.submitQuestionBtn) dom.submitQuestionBtn.disabled = true;
  if (dom.cancelQuestionBtn) dom.cancelQuestionBtn.disabled = true;
  if (dom.closeQuestionBtn) dom.closeQuestionBtn.disabled = true;
  try {
    await api(`/api/threads/${encodeURIComponent(threadId)}/questions/${encodeURIComponent(qid)}`, {
      method: 'POST',
      body: payload,
    });
    state.pendingQuestions.delete(threadId);
    refreshAttention();
    renderThreads();
    renderQuestionModal();
    if (payload.cancelled) toast('Question dismissed.', 'info', 2200);
  } catch (err) {
    toast(err.message || 'Could not submit the answer.', 'error');
  } finally {
    runtime.questionSubmitting = false;
    updateSubmitButton();
    if (dom.cancelQuestionBtn) dom.cancelQuestionBtn.disabled = false;
    if (dom.closeQuestionBtn) dom.closeQuestionBtn.disabled = false;
  }
}

export function handleQuestionEvent(threadId, type, event) {
  const id = String(threadId || '');
  if (!id) return;

  if (type === 'question') {
    const pending = normalizePendingQuestion(event.question);
    if (!pending) return;
    state.pendingQuestions.set(id, pending);
    notifyQuestion(id, pending);
    refreshAttention();
    renderThreads();
    if (id === state.currentThreadId) {
      removeQuickReplies();
      renderQuestionModal();
    }
    return;
  }

  const pending = state.pendingQuestions.get(id);
  if (pending && event.toolId && pending.id && pending.id !== event.toolId) return;
  state.pendingQuestions.delete(id);
  refreshAttention();
  renderThreads();
  if (id === state.currentThreadId) {
    renderQuestionModal();
    renderQuickReplies();
  }
}

export const CHOICE_PHRASE_RE = /\b(choose|select|which|options?|prefer|would you like)\b/i;

/* Exclude `[` inside link/image text so unmatched `[` runs fail in O(1) per
   character instead of O(n^2), and bound the scanned prefix since labels are
   truncated to 90 chars anyway. */
const CHOICE_LABEL_SCAN_LIMIT = 2048;

export function cleanChoiceLabel(text) {
  let label = String(text || '')
    .replace(/\s+/g, ' ')
    .slice(0, CHOICE_LABEL_SCAN_LIMIT)
    .replace(/!\[[^\[\]]*\]\([^)]*\)/g, '')
    .replace(/\[([^\[\]]+)\]\([^)]*\)/g, '$1')
    .replace(/[*_~`]+/g, '')
    .replace(/\s+/g, ' ')
    .trim()
    .replace(/^[—–-]\s*/, '');
  if (label.length > 90) label = `${label.slice(0, 89).trimEnd()}…`;
  return label;
}

/* Pull a numbered choice list out of the final assistant message. Returns []
   unless the message also reads like a question or explicitly offers options. */
export function extractChoiceOptions(text) {
  const source = String(text || '');
  if (!source.trim()) return [];
  if (!source.includes('?') && !CHOICE_PHRASE_RE.test(source)) return [];

  const items = [];
  let fence = null;
  for (const line of source.split(/\r?\n/)) {
    const fenceMatch = /^\s{0,3}(```+|~~~+)/.exec(line);
    if (fenceMatch) {
      if (!fence) fence = fenceMatch[1][0];
      else if (fenceMatch[1][0] === fence) fence = null;
      continue;
    }
    if (fence) continue;

    /* `(.*)` instead of `(.+?)\s*$`: the lazy form re-scans the whole
       whitespace tail at every position (quadratic). cleanChoiceLabel trims. */
    const match = /^\s{0,3}(?:\*\*)?(\d{1,2})[.)](?:\*\*)?\s+(.*)$/.exec(line);
    if (!match) continue;
    const label = cleanChoiceLabel(match[2]);
    if (!label) continue;
    items.push({ num: Number(match[1]), label, value: label });
  }

  if (items.length < 2 || items.length > 6) return [];
  for (let i = 0; i < items.length; i += 1) {
    if (items[i].num !== i + 1) return [];
  }
  return items;
}

export function lastAssistantText() {
  /* A just-finished live turn is fresher than the persisted snapshot; only its
     final text is retained after finishTurn() releases the turn DOM graph. */
  if (state.lastAssistantText && state.lastAssistantText.trim()) return state.lastAssistantText;
  const last = state.messages[state.messages.length - 1];
  if (!last || last.role !== 'assistant') return '';
  return last.content || '';
}

export function removeQuickReplies() {
  if (!dom.messagesInner) return;
  for (const node of [...dom.messagesInner.querySelectorAll('.quick-reply-bar')]) node.remove();
}

export function renderQuickReplies() {
  if (!dom.messagesInner) return;
  removeQuickReplies();

  const threadId = state.currentThreadId;
  if (!threadId || isThreadRunning(threadId)) return;
  if (state.pendingQuestions.has(threadId)) return;

  const options = extractChoiceOptions(lastAssistantText());
  if (options.length < 2) return;

  const bar = el('div', 'quick-reply-bar');
  bar.appendChild(el('div', 'quick-reply-head', 'Quick reply'));

  const list = el('div', 'quick-reply-list');
  for (const option of options) {
    const btn = el('button', 'quick-reply-btn');
    btn.type = 'button';
    btn.title = option.label;
    btn.appendChild(el('span', 'quick-reply-num', String(option.num)));
    btn.appendChild(el('span', 'quick-reply-text', option.label));
    btn.addEventListener('click', () => {
      if (!state.currentThreadId || isThreadRunning(state.currentThreadId)) return;
      removeQuickReplies();
      dom.prompt.value = option.value;
      dom.prompt.dispatchEvent(new Event('input', { bubbles: true }));
      sendMessage();
    });
    list.appendChild(btn);
  }

  const other = el('button', 'quick-reply-btn quick-reply-other', 'Other…');
  other.type = 'button';
  other.addEventListener('click', () => {
    removeQuickReplies();
    dom.prompt.focus();
  });
  list.appendChild(other);

  bar.appendChild(list);
  dom.messagesInner.appendChild(bar);
  if (isNearBottom()) scrollToBottom();
}
