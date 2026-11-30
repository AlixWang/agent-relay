// Behavioural regression test for the muse-chat route generation and the
// single page-clock tick.
//
//   node internal/web/ui/_muse-chat-clock.test.mjs
//
// The review finding: openMuseChatRoute() awaits refreshMuse(), and if the
// operator leaves muse-chat during that await, stopMuseChat() clears the old
// timer but the resumed async function used to start a fresh 1s interval. The
// same value was also patched from both the page clock and the network render.
// These checks drive the real module functions and a fake timer/dom, not just
// rendered HTML.
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const mod = await import(pathToFileURL(path.join(here, 'js', 'muse.js')).href);
const router = await import(pathToFileURL(path.join(here, 'js', 'router.js')).href);
const {
  museState, openMuseChatRoute, stopMuseChat, startMuseChatClock,
  stopMuseChatClock, renderMuseChatMessages,
} = mod;
const { setRoute, onRoute } = router;

const assert = (cond, msg) => {
  if (!cond) {
    console.error('FAIL: ' + msg);
    process.exit(1);
  }
};

const BASE = 1_900_000_000;
const WAITING_JOB = {
  chat_id: 'mc_1', status: 'waiting', text: 'hi', reply: null,
  partial_text: '', warnings: [], error: null, cancel: '',
  created_at: BASE, updated_at: BASE, deadline_at: BASE + 100, approvals: [],
};
const ACCOUNTS = {
  accounts: [{
    id: 'ma_1', peer_id: 'alice', label: 'Alice', chat_enabled: true,
    enabled: true, auth_state: 'ok', last_attempt_ok: true,
    expires_at: BASE + 86400, auto_wake: false, peer_online: true,
  }],
  facets: { total: 1, ok: 1, needs_reauth: 0, auto_wake: 0, offline: 0, wake_unconfirmed: 0 },
  status: {},
  chat_status: { deploy_enabled: true, runtime_enabled: true, max_budget_secs: 300 },
};
const THREAD = { peer_id: 'alice', session: '', sessions: [], jobs: [WAITING_JOB] };

// ---- globals: fake timers, DOM and fetch ----------------------------------
const realNow = Date.now;
const realDocument = globalThis.document;
const realLocation = globalThis.location;
const realHistory = globalThis.history;
const realLocalStorage = globalThis.localStorage;
const realFetch = globalThis.fetch;
const realSetTimeout = globalThis.setTimeout;
const realClearTimeout = globalThis.clearTimeout;
const realSetInterval = globalThis.setInterval;
const realClearInterval = globalThis.clearInterval;

let nextTimer = 1;
const intervals = new Map();
const timeouts = new Map();
globalThis.setInterval = (fn, ms) => {
  const id = nextTimer++;
  intervals.set(id, { fn, ms });
  return id;
};
globalThis.clearInterval = (id) => { intervals.delete(id); };
globalThis.setTimeout = (fn, ms) => {
  const id = nextTimer++;
  timeouts.set(id, { fn, ms });
  return id;
};
globalThis.clearTimeout = (id) => { timeouts.delete(id); };
Date.now = () => BASE * 1000;

const elements = {};
const tbody = {
  _html: '',
  get innerHTML() { return this._html; },
  set innerHTML(v) { this._html = v; },
  querySelector: () => null,
  querySelectorAll: () => [],
};
elements.museTable = { querySelector: (sel) => (sel === 'tbody' ? tbody : null) };
elements.mchatErr = { textContent: '', hidden: true };
elements.mchatBudget = { options: [{ value: '300' }], add() {}, value: '' };

globalThis.document = {
  getElementById: (id) => elements[id] || null,
  querySelectorAll: () => [],
  querySelector: () => null,
  body: { classList: { toggle() {}, add() {}, remove() {} } },
  documentElement: { dataset: {} },
};
globalThis.location = { hash: '' };
globalThis.history = {
  replaceState(_state, _title, url) { globalThis.location.hash = url; },
};
globalThis.localStorage = { getItem: () => null, setItem() {} };

function makeStream({ deadline = WAITING_JOB.deadline_at, card = null } = {}) {
  const state = {
    writes: 0, countdownQueries: 0, cardQueries: 0,
    html: '', hasCountdown: false, hasCard: false,
  };
  const countdown = { dataset: { deadline: String(deadline) }, textContent: '' };
  const stream = {
    dataset: {}, scrollTop: 0, clientHeight: 100, scrollHeight: 400,
    get innerHTML() { return state.html; },
    set innerHTML(v) {
      state.writes++;
      state.html = v;
      // Mirror what a real innerHTML replacement does to the patch targets:
      // a frozen card loses the job countdown, but keeps the approval card.
      state.hasCountdown = v.includes('mchat-countdown');
      state.hasCard = v.includes('mchat-approval-card');
    },
    querySelectorAll(sel) {
      if (sel === '.mchat-countdown') {
        state.countdownQueries++;
        return state.hasCountdown ? [countdown] : [];
      }
      if (sel === '[data-chat-draft]') return [];
      if (sel === '.mchat-approval-card') {
        state.cardQueries++;
        return state.hasCard && card ? [card] : [];
      }
      return [];
    },
  };
  return { stream, state, countdown };
}

function makeApprovalCard({ id = 'ap_dual', relay, expires, first = 0 }) {
  const relayEl = { dataset: { approvalRelayDeadline: String(relay) }, textContent: '' };
  const expiryEl = { dataset: { approvalExpires: String(expires) }, textContent: '' };
  const firstEl = first ? { dataset: { approvalFirstActionable: String(first) }, textContent: '' } : null;
  const nearLeft = { textContent: '' };
  const nearEl = null;
  const buttons = [{ dataset: { approvalId: id, approvalAct: 'deny' }, disabled: false }];
  const card = {
    dataset: { approvalId: id },
    querySelector(sel) {
      if (sel === '[data-approval-expires]') return expiryEl;
      if (sel === '[data-approval-relay-deadline]') return relayEl;
      if (sel === '[data-approval-first-actionable]') return firstEl;
      if (sel === '[data-approval-near]') return nearEl;
      return null;
    },
    querySelectorAll(sel) {
      return sel === 'button[data-approval-act]' ? buttons : [];
    },
  };
  buttons.forEach((b) => { b.closest = () => card; });
  return { card, relayEl, expiryEl, nearLeft, buttons };
}

let accountsMode = 'immediate';
let resolveAccounts = null;
const response = (body) => ({
  ok: true, status: 200, statusText: 'OK', json: async () => body,
});
globalThis.fetch = (url) => {
  const u = String(url);
  if (u === '/admin/muse/accounts') {
    if (accountsMode === 'deferred') {
      return new Promise((resolve) => { resolveAccounts = () => resolve(response(ACCOUNTS)); });
    }
    return Promise.resolve(response(ACCOUNTS));
  }
  if (u.startsWith('/admin/muse/chat/thread')) return Promise.resolve(response(THREAD));
  return Promise.reject(new Error('unexpected fetch ' + u));
};

function resetChatState() {
  Object.assign(museState, {
    accounts: [], facets: {}, status: null, peers: [], loaded: false, error: '',
    chatStatus: null, chatThread: null, chatPeer: '', chatSession: '', chatJob: null,
    chatTimer: null, chatClockTimer: null, chatLoading: false, chatError: '',
    chatLoadToken: 0, chatPollToken: 0, chatRouteGen: 0, chatSending: false,
    chatSig: '', chatSeen: null, chatApprovalBusy: {}, chatApprovalError: {},
    chatApprovalAnnounced: {}, chatApprovalNearWarned: {},
  });
  intervals.clear();
  timeouts.clear();
  nextTimer = 1;
}

// Route the real app router through the real enter/leave handlers.
let pendingEntry = null;
onRoute('muse-chat', () => { pendingEntry = openMuseChatRoute(); }, stopMuseChat);

async function main() {
  // -- 1. leave during refreshMuse(): the deferred entry must not start a clock.
  resetChatState();
  accountsMode = 'deferred';
  resolveAccounts = null;
  const first = makeStream();
  elements.mchatStream = first.stream;
  globalThis.location.hash = '#muse-chat?peer=alice';
  setRoute('muse-chat');
  const deferredEntry = pendingEntry;
  assert(deferredEntry, 'router entered muse-chat and invoked the real enter handler');
  assert(typeof resolveAccounts === 'function', 'refreshMuse is suspended on the accounts request');
  assert(museState.chatPeer === '', 'entry has not set chat state before the await resolves');

  globalThis.location.hash = '#muse';
  setRoute('muse');
  assert(museState.chatRouteGen > 0, 'leaving bumps the route generation');
  const writesBeforeResume = first.state.writes;
  resolveAccounts();
  await deferredEntry;

  assert(intervals.size === 0, 'no interval survives when the route is left during refreshMuse');
  assert(museState.chatPeer === '', 'stale entry did not set the chat peer after the leave');
  assert(first.state.writes === writesBeforeResume, 'stale entry did not render the chat stream');
  assert(first.state.countdownQueries === 0, 'stale entry did not patch live text');

  // -- 2. re-enter: the clock must work again and follow a real tick.
  accountsMode = 'immediate';
  const second = makeStream();
  elements.mchatStream = second.stream;
  globalThis.location.hash = '#muse-chat?peer=alice';
  pendingEntry = null;
  setRoute('muse-chat');
  assert(pendingEntry, 're-entry invoked the real enter handler');
  await pendingEntry;

  assert(museState.chatPeer === 'alice', 're-entry selected the member');
  assert(intervals.size === 1, 're-entry started exactly one clock interval');
  assert(second.state.hasCountdown === true, 'the thread render produced a countdown target');
  assert(second.countdown.textContent === '100s', 'the clock painted the initial countdown');
  assert(second.state.countdownQueries > 0, 'the clock tick queried the countdown target');

  const [[clockId, clock]] = [...intervals.entries()];
  Date.now = () => (BASE + 10) * 1000;
  clock.fn();
  assert(second.countdown.textContent === '90s', 'a later clock tick updates the countdown');
  assert(intervals.size === 1, 'clock ticks do not stack intervals');

  // -- 3. a generation-invalidated interval self-clears instead of spinning.
  second.countdown.textContent = '';
  museState.chatRouteGen += 1; // simulate a leave/entry racing a queued callback
  clock.fn();
  assert(!intervals.has(clockId), 'a stale interval callback cleared itself');
  assert(museState.chatClockTimer === null, 'a stale interval callback released the timer slot');
  assert(second.countdown.textContent === '', 'a stale interval callback did not patch');

  startMuseChatClock(museState.chatRouteGen - 1);
  assert(intervals.size === 0, 'startMuseChatClock refuses to start with a stale generation');

  // -- 4. the poll render writes structure only; the clock is the sole patcher.
  const dualCard = makeApprovalCard({
    id: 'ap_dual', relay: BASE + 100, expires: (BASE + 200) * 1000, first: 0,
  });
  const dualJob = {
    ...WAITING_JOB,
    updated_at: BASE + 1,
    approvals: [{
      approval_id: 'ap_dual', status: 'pending', state: 'pending',
      method: 'POST', display: 'POST httpbin.org', path: 'https://httpbin.org',
      decision_options: ['deny'], deny: true, allow_once: false, allow_always: false,
      actionable: true, association: 'round',
      request_expires_at_ms: (BASE + 200) * 1000,
      last_observed_at_ms: (BASE - 10) * 1000,
      first_actionable_at_ms: (BASE - 10) * 1000,
    }],
  };
  const third = makeStream({ deadline: dualJob.deadline_at, card: dualCard.card });
  elements.mchatStream = third.stream;
  museState.chatPeer = 'alice';
  museState.chatThread = { jobs: [dualJob] };
  museState.chatSig = '';
  museState.chatSeen = null;
  museState.chatApprovalBusy = {};
  museState.chatApprovalError = {};
  museState.chatApprovalAnnounced = {};
  museState.chatApprovalNearWarned = {};
  // Keep the same relative fixture as the previous round: relay deadline at
  // +100s (Unix seconds), Muse expiry at +200s (Unix milliseconds), job
  // deadline at +100s. Start the clock at +50s so the two clocks differ.
  Date.now = () => (BASE + 50) * 1000;

  renderMuseChatMessages();
  assert(third.state.writes === 1, 'the poll render wrote the thread structure');
  assert(third.state.countdownQueries === 0, 'the poll render never queries the countdown target');
  assert(third.state.cardQueries === 0, 'the poll render never queries the approval card');
  assert(third.countdown.textContent === '', 'the poll render left live text to the clock');
  assert(dualCard.relayEl.textContent === '' && dualCard.expiryEl.textContent === '',
    'the poll render left approval live text to the clock');

  startMuseChatClock();
  assert(intervals.size === 1, 'the clock is the single active tick entry');
  assert(third.countdown.textContent === '50s', 'clock tick owns the job countdown');
  assert(dualCard.relayEl.textContent === '50s', 'relay deadline is still seconds');
  assert(dualCard.expiryEl.textContent === '2 分钟', 'Muse expiry is milliseconds (150s away)');

  Date.now = () => (BASE + 110) * 1000;
  [...intervals.values()][0].fn();
  assert(third.countdown.textContent === '0s', 'job countdown reached its floor');
  assert(dualCard.relayEl.textContent === '已停止等待', 'relay clock reports the job wait ended');
  assert(dualCard.expiryEl.textContent === '1 分钟', 'Muse expiry keeps counting after the relay wait');
  assert(intervals.size === 1, 'the clock remains the single tick entry after a poll render');

  // Freeze the job: the job countdown disappears from the structure, but the
  // approval card's Muse expiry must keep ticking on the same clock.
  museState.chatThread = {
    jobs: [{ ...dualJob, status: 'timeout', updated_at: BASE + 111 }],
  };
  renderMuseChatMessages();
  assert(third.state.hasCountdown === false, 'frozen job render has no countdown placeholder');
  assert(dualCard.expiryEl.textContent === '1 分钟', 'poll render did not reset the Muse expiry text');
  Date.now = () => (BASE + 150) * 1000;
  [...intervals.values()][0].fn();
  assert(dualCard.expiryEl.textContent === '50s', 'frozen card Muse expiry still follows the clock');
  assert(dualCard.relayEl.textContent === '已停止等待', 'relay stays stopped after the job froze');

  // -- cleanup
  globalThis.location.hash = '#muse';
  setRoute('muse');
  assert(intervals.size === 0, 'leaving stops every clock interval');

  console.log('ok muse chat clock');
}

try {
  await main();
} finally {
  Date.now = realNow;
  globalThis.document = realDocument;
  globalThis.location = realLocation;
  globalThis.history = realHistory;
  globalThis.localStorage = realLocalStorage;
  globalThis.fetch = realFetch;
  globalThis.setTimeout = realSetTimeout;
  globalThis.clearTimeout = realClearTimeout;
  globalThis.setInterval = realSetInterval;
  globalThis.clearInterval = realClearInterval;
}
