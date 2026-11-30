// Behavioural regression test for the muse-chat route generation, the single
// page-clock tick, and live-text ownership across structural re-renders.
//
//   node internal/web/ui/_muse-chat-clock.test.mjs
//
// The third review round found four remaining edges in the previous fix:
//   1. Medium — openMuseChatRoute() checked the generation only after
//      refreshMuse() returned, but the refresh had already written accounts and
//      chatStatus. A stale accounts response overwrote the newer route's state.
//   2. Medium — a structural re-render (first draft, frozen approval card)
//      replaced the live nodes and left the countdown blank until the next
//      interval tick.
//   3. Low — the stale thread load's `finally` still cleared chatLoading after
//      the operator had left the route.
//   4. Low — startMuseChatClock(staleGen) stopped a live valid clock before it
//      checked the generation.
// These checks drive the real module functions with fake timers, DOM and fetch.
// The stub innerHTML setter rebuilds its patch targets from the new markup, so a
// test can only read the node that is actually on screen after a re-render.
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
// The stale payload of the out-of-order refresh: no accounts, chat deployment
// switched off. If it lands after the newer entry, none of it may be applied.
const STALE_ACCOUNTS = {
  accounts: [],
  facets: { total: 0, ok: 0, needs_reauth: 0, auto_wake: 0, offline: 0, wake_unconfirmed: 0 },
  status: {},
  chat_status: { deploy_enabled: false, runtime_enabled: false, max_budget_secs: 300 },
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

// ---- stub DOM: a re-render detaches the old nodes -------------------------
//
// The previous round's stub returned one pre-built countdown/card object no
// matter how often innerHTML was replaced, so a test could "verify" the live
// text against a node that was no longer on screen. These builders parse the
// markup that was just written and create fresh nodes, exactly like the browser
// does when innerHTML discards the old tree.

function buildCountdown(html) {
  const m = html.match(/<span class="mchat-countdown" data-deadline="(\d+)"><\/span>/);
  if (!m) return null;
  return { dataset: { deadline: m[1] }, textContent: '' };
}

function buildDraft(html) {
  const m = html.match(/data-chat-draft="([^"]+)"/);
  if (!m) return null;
  const target = { textContent: '' };
  return {
    dataset: { chatDraft: m[1] },
    target,
    querySelector(sel) { return sel === '.mchat-draft-text' ? target : null; },
  };
}

function buildCard(html) {
  if (!html.includes('mchat-approval-card')) return null;
  const attr = (name) => {
    const m = html.match(new RegExp(name + '="(\\d+)"'));
    return m ? m[1] : '';
  };
  const idm = html.match(/<article class="mchat-approval-card" data-approval-id="([^"]+)"/);
  const expires = attr('data-approval-expires');
  const relay = attr('data-approval-relay-deadline');
  const first = attr('data-approval-first-actionable');
  const hasNear = /data-approval-near(?=[\s>])/.test(html);
  const expiryEl = expires ? { dataset: { approvalExpires: expires }, textContent: '' } : null;
  const relayEl = relay ? { dataset: { approvalRelayDeadline: relay }, textContent: '' } : null;
  const firstEl = first ? { dataset: { approvalFirstActionable: first }, textContent: '' } : null;
  const nearLeftEl = hasNear ? { textContent: '' } : null;
  const nearEl = hasNear
    ? { hidden: true, querySelector: (sel) => (sel === '[data-approval-near-left]' ? nearLeftEl : null) }
    : null;
  const buttons = [...html.matchAll(/<button[^>]*data-approval-act="([^"]+)"[^>]*data-approval-id="([^"]+)"[^>]*>/g)]
    .map((m) => ({ dataset: { approvalAct: m[1], approvalId: m[2] }, disabled: false }));
  const card = {
    dataset: { approvalId: idm ? idm[1] : '' },
    querySelector(sel) {
      switch (sel) {
        case '[data-approval-expires]': return expiryEl;
        case '[data-approval-relay-deadline]': return relayEl;
        case '[data-approval-first-actionable]': return firstEl;
        case '[data-approval-near]': return nearEl;
        case '[data-approval-near-left]': return nearLeftEl;
        default: return null;
      }
    },
    querySelectorAll(sel) { return sel === 'button[data-approval-act]' ? buttons : []; },
  };
  return { card, expiryEl, relayEl, firstEl, nearEl, nearLeftEl, buttons };
}

function makeStream() {
  const state = {
    writes: 0, countdownQueries: 0, cardQueries: 0, html: '',
    countdown: null, draft: null, card: null, cardInfo: null,
  };
  const stream = {
    dataset: {}, scrollTop: 0, clientHeight: 100, scrollHeight: 400,
    get innerHTML() { return state.html; },
    set innerHTML(v) {
      state.writes++;
      state.html = v;
      // innerHTML discards every old node; rebuild the patch targets from the
      // markup that is now on screen.
      state.countdown = buildCountdown(v);
      state.draft = buildDraft(v);
      state.cardInfo = buildCard(v);
      state.card = state.cardInfo ? state.cardInfo.card : null;
    },
    querySelectorAll(sel) {
      if (sel === '.mchat-countdown') {
        state.countdownQueries++;
        return state.countdown ? [state.countdown] : [];
      }
      if (sel === '[data-chat-draft]') return state.draft ? [state.draft] : [];
      if (sel === '.mchat-approval-card') {
        state.cardQueries++;
        return state.card ? [state.card] : [];
      }
      return [];
    },
  };
  return { stream, state };
}

let accountsMode = 'immediate';
let threadMode = 'immediate';
const pendingAccounts = [];
const pendingThreads = [];
const response = (body) => ({
  ok: true, status: 200, statusText: 'OK', json: async () => body,
});
const errorResponse = (status, body = {}) => ({
  ok: false, status, statusText: 'ERR', json: async () => body,
});
globalThis.fetch = (url) => {
  const u = String(url);
  if (u === '/admin/muse/accounts') {
    if (accountsMode === 'deferred') {
      return new Promise((resolve, reject) => { pendingAccounts.push({ resolve, reject }); });
    }
    return Promise.resolve(response(ACCOUNTS));
  }
  if (u.startsWith('/admin/muse/chat/thread')) {
    if (threadMode === 'deferred') {
      return new Promise((resolve, reject) => { pendingThreads.push({ resolve, reject }); });
    }
    return Promise.resolve(response(THREAD));
  }
  return Promise.reject(new Error('unexpected fetch ' + u));
};

function resetChatState() {
  // Drop the live clock through the production stop entry: it also clears the
  // module-level tick registration, so a previous section's closure cannot
  // patch the next section's stream.
  stopMuseChatClock();
  Object.assign(museState, {
    accounts: [], facets: {}, status: null, peers: [], loaded: false, error: '',
    chatStatus: null, chatThread: null, chatPeer: '', chatSession: '', chatJob: null,
    chatTimer: null, chatClockTimer: null, chatLoading: false, chatError: '',
    chatLoadToken: 0, chatPollToken: 0, chatRouteGen: 0, chatSending: false,
    chatSig: '', chatSeen: null, chatApprovalBusy: {}, chatApprovalError: {},
    chatApprovalAnnounced: {}, chatApprovalNearWarned: {},
  });
  accountsMode = 'immediate';
  threadMode = 'immediate';
  pendingAccounts.length = 0;
  pendingThreads.length = 0;
  tbody._html = '';
  intervals.clear();
  timeouts.clear();
  nextTimer = 1;
}

// Let the immediate (non-deferred) responses resolve so an entry reaches its
// next await. A real macrotask flushes every pending microtask first.
const flush = () => new Promise((resolve) => realSetTimeout(resolve, 0));

// Route the real app router through the real enter/leave handlers.
let pendingEntry = null;
onRoute('muse-chat', () => { pendingEntry = openMuseChatRoute(); }, stopMuseChat);

async function main() {
  // -- 1. leave during refreshMuse(): the deferred entry must not start a clock.
  resetChatState();
  accountsMode = 'deferred';
  const first = makeStream();
  elements.mchatStream = first.stream;
  globalThis.location.hash = '#muse-chat?peer=alice';
  setRoute('muse-chat');
  const deferredEntry = pendingEntry;
  assert(deferredEntry, 'router entered muse-chat and invoked the real enter handler');
  assert(pendingAccounts.length === 1, 'refreshMuse is suspended on the accounts request');
  assert(museState.chatPeer === '', 'entry has not set chat state before the await resolves');

  globalThis.location.hash = '#muse';
  setRoute('muse');
  assert(museState.chatRouteGen > 0, 'leaving bumps the route generation');
  const writesBeforeResume = first.state.writes;
  pendingAccounts[0].resolve(response(ACCOUNTS));
  await deferredEntry;

  assert(intervals.size === 0, 'no interval survives when the route is left during refreshMuse');
  assert(museState.chatPeer === '', 'stale entry did not set the chat peer after the leave');
  assert(first.state.writes === writesBeforeResume, 'stale entry did not render the chat stream');
  assert(first.state.countdownQueries === 0, 'stale entry did not patch live text');

  // -- 2. Medium: two overlapping entries, the NEW accounts response lands
  //       first. The stale response must be discarded inside refreshMuse, not
  //       after it returns (the refresh already wrote accounts/chatStatus).
  resetChatState();
  accountsMode = 'deferred';
  const overlapped = makeStream();
  elements.mchatStream = overlapped.stream;
  globalThis.location.hash = '#muse-chat?peer=alice';
  setRoute('muse-chat');
  const oldEntry = pendingEntry;
  assert(pendingAccounts.length === 1, 'old entry is suspended on the accounts request');
  setRoute('muse-chat'); // a newer entry on the same route, e.g. a hash re-entry
  const newEntry = pendingEntry;
  assert(pendingAccounts.length === 2, 'new entry issued its own accounts request');

  pendingAccounts[1].resolve(response(ACCOUNTS)); // new response first
  await newEntry;
  assert(museState.accounts.length === 1 && museState.accounts[0].peer_id === 'alice',
    'the newer entry applied its accounts');
  assert(!!museState.chatStatus && museState.chatStatus.deploy_enabled === true,
    'the newer entry applied the deployed chat status');
  assert(tbody._html.includes('ma_1'), 'the newer entry rendered the account row');
  const writesAfterNewEntry = overlapped.state.writes;

  pendingAccounts[0].resolve(response(STALE_ACCOUNTS)); // stale response last
  await oldEntry;
  assert(museState.accounts.length === 1 && museState.accounts[0].peer_id === 'alice',
    'the stale accounts response did not clear the newer account list');
  assert(!!museState.chatStatus && museState.chatStatus.deploy_enabled === true,
    'the stale accounts response did not switch chat deployment back off');
  assert(tbody._html.includes('ma_1'), 'the stale accounts response did not re-render an empty table');
  assert(overlapped.state.writes === writesAfterNewEntry, 'the stale refresh did not touch the chat stream');
  assert(intervals.size === 1, 'the stale entry did not start or stop a clock');

  // -- 2b. Medium: same race, but the stale refresh fails. The catch branch must
  //        drop it before writing museState.error.
  resetChatState();
  accountsMode = 'deferred';
  elements.mchatStream = makeStream().stream;
  setRoute('muse-chat');
  const failingOldEntry = pendingEntry;
  setRoute('muse-chat');
  const healthyNewEntry = pendingEntry;
  assert(pendingAccounts.length === 2, 'both entries are suspended on the accounts request');
  pendingAccounts[1].resolve(response(ACCOUNTS));
  await healthyNewEntry;
  pendingAccounts[0].reject(errorResponse(500, { error: 'accounts exploded' }));
  await failingOldEntry;
  assert(museState.error === '', 'the stale failed refresh did not write museState.error');
  assert(museState.accounts.length === 1, 'the stale failed refresh kept the newer accounts');
  assert(tbody._html.includes('ma_1'), 'the stale failed refresh did not render an error state');

  // -- 3. re-enter: the clock must work again and follow a real tick.
  resetChatState();
  const second = makeStream();
  elements.mchatStream = second.stream;
  globalThis.location.hash = '#muse-chat?peer=alice';
  pendingEntry = null;
  setRoute('muse-chat');
  assert(pendingEntry, 're-entry invoked the real enter handler');
  await pendingEntry;

  assert(museState.chatPeer === 'alice', 're-entry selected the member');
  assert(intervals.size === 1, 're-entry started exactly one clock interval');
  assert(second.state.html.includes('mchat-countdown'), 'the thread render produced a countdown target');
  assert(second.state.countdown.textContent === '100s', 'the clock painted the initial countdown');
  assert(second.state.countdownQueries > 0, 'the clock tick queried the countdown target');

  // -- 4. Low: a stale start must not tear down the live clock. The generation
  //       check now runs BEFORE stopMuseChatClock().
  const liveId = museState.chatClockTimer;
  assert(intervals.has(liveId), 'the live clock owns a real interval');
  startMuseChatClock(museState.chatRouteGen - 1);
  assert(museState.chatClockTimer === liveId, 'a stale start left the live timer slot untouched');
  assert(intervals.has(liveId), 'a stale start did not clear the live interval');
  Date.now = () => (BASE + 10) * 1000;
  intervals.get(liveId).fn();
  assert(second.state.countdown.textContent === '90s', 'the live clock still ticks after a stale start');
  assert(intervals.size === 1, 'a stale start did not add an interval');

  // -- 5. a generation-invalidated interval self-clears instead of spinning.
  second.state.countdown.textContent = '';
  museState.chatRouteGen += 1; // simulate a leave/entry racing a queued callback
  intervals.get(liveId).fn();
  assert(!intervals.has(liveId), 'a stale interval callback cleared itself');
  assert(museState.chatClockTimer === null, 'a stale interval callback released the timer slot');
  assert(second.state.countdown.textContent === '', 'a stale interval callback did not patch');

  startMuseChatClock(museState.chatRouteGen - 1);
  assert(intervals.size === 0, 'startMuseChatClock refuses to start with a stale generation');

  // -- 6. Medium: a structural re-render must repaint the NEW live nodes before
  //       the next interval, without opening a second patch path.
  const draftJob = {
    ...WAITING_JOB,
    updated_at: BASE + 1,
    partial_text: 'first draft',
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
  const fourth = makeStream();
  elements.mchatStream = fourth.stream;
  museState.chatPeer = 'alice';
  museState.chatThread = { jobs: [WAITING_JOB] };
  museState.chatSig = '';
  museState.chatSeen = null;
  museState.chatApprovalBusy = {};
  museState.chatApprovalError = {};
  museState.chatApprovalAnnounced = {};
  museState.chatApprovalNearWarned = {};
  Date.now = () => BASE * 1000;

  // Production order on entry: render the structure, then start the clock,
  // whose immediate tick paints the placeholders of that final structure.
  renderMuseChatMessages();
  assert(fourth.state.writes === 1, 'the entry render wrote the thread structure');
  startMuseChatClock(museState.chatRouteGen);
  assert(fourth.state.countdown.textContent === '100s', 'the clock painted the entry structure');

  // First poll draft: the draft alert appears, so the poll render replaces the
  // structure. The countdown, draft and approval clocks must be repainted in the
  // NEW nodes immediately — before any interval callback runs.
  museState.chatThread = { jobs: [draftJob] };
  renderMuseChatMessages();
  assert(fourth.state.writes === 2, 'the first draft rewrote the structure once');
  assert(fourth.state.countdown.textContent === '100s',
    'a structural re-render repainted the NEW job countdown before the next interval');
  assert(fourth.state.draft && fourth.state.draft.target.textContent === 'first draft',
    'a structural re-render repainted the NEW draft node before the next interval');
  assert(fourth.state.cardInfo && fourth.state.cardInfo.expiryEl.textContent === '3 分钟',
    'a structural re-render repainted the NEW approval expiry before the next interval');
  assert(fourth.state.cardInfo.relayEl.textContent === '1 分钟',
    'a structural re-render repainted the NEW relay deadline before the next interval');
  assert(intervals.size === 1, 'a structural re-render did not start a second interval');

  // Clock keeps owning `now`: relay deadline is Unix seconds (+100s), Muse
  // expiry is Unix milliseconds (+200s), job deadline is +100s.
  Date.now = () => (BASE + 50) * 1000;
  [...intervals.values()][0].fn();
  assert(fourth.state.countdown.textContent === '50s', 'the job countdown follows the clock');
  assert(fourth.state.cardInfo.relayEl.textContent === '50s', 'relay deadline is still seconds');
  assert(fourth.state.cardInfo.expiryEl.textContent === '2 分钟', 'Muse expiry is milliseconds (150s away)');

  Date.now = () => (BASE + 110) * 1000;
  [...intervals.values()][0].fn();
  assert(fourth.state.countdown.textContent === '0s', 'job countdown reached its floor');
  assert(fourth.state.cardInfo.relayEl.textContent === '已停止等待', 'relay clock reports the job wait ended');
  assert(fourth.state.cardInfo.expiryEl.textContent === '1 分钟', 'Muse expiry keeps counting after the relay wait');

  // Freeze the job: the countdown disappears and the approval card is rebuilt.
  // Read the NEW card node immediately after the render, with no interval tick
  // in between — the previous test reused the detached old node here.
  const frozenCardInfo = fourth.state.cardInfo;
  const frozenCountdown = fourth.state.countdown;
  museState.chatThread = {
    jobs: [{ ...draftJob, status: 'timeout', updated_at: BASE + 111 }],
  };
  renderMuseChatMessages();
  assert(fourth.state.writes === 3, 'freezing the job rewrote the structure once');
  assert(fourth.state.countdown === null && frozenCountdown.textContent === '0s',
    'the frozen structure dropped the countdown and did not patch the detached node');
  assert(fourth.state.cardInfo !== frozenCardInfo, 'the frozen structure built a NEW approval card node');
  assert(fourth.state.cardInfo.expiryEl.textContent === '1 分钟',
    'the frozen card NEW node was repainted before the next interval');
  assert(fourth.state.cardInfo.relayEl.textContent === '已停止等待',
    'the frozen card NEW relay node was repainted before the next interval');
  assert(fourth.state.draft.target.textContent === 'first draft',
    'the frozen card NEW draft node was repainted before the next interval');

  Date.now = () => (BASE + 150) * 1000;
  [...intervals.values()][0].fn();
  assert(fourth.state.cardInfo.expiryEl.textContent === '50s', 'frozen card Muse expiry still follows the clock');
  assert(fourth.state.cardInfo.relayEl.textContent === '已停止等待', 'relay stays stopped after the job froze');
  assert(intervals.size === 1, 'the clock remains the single tick entry after structural re-renders');

  // -- 7. Low: leaving while a thread request is suspended resets chatLoading
  //       and the stale `finally` must not write it (nor render).
  resetChatState();
  threadMode = 'deferred';
  const leaving = makeStream();
  elements.mchatStream = leaving.stream;
  globalThis.location.hash = '#muse-chat?peer=alice';
  setRoute('muse-chat');
  const loadingEntry = pendingEntry;
  await flush();
  assert(pendingThreads.length === 1, 'the thread request is suspended');
  assert(museState.chatLoading === true, 'the pending thread load owns the loading flag');

  globalThis.location.hash = '#muse';
  setRoute('muse');
  assert(museState.chatLoading === false, 'leaving the route reset the loading flag');
  const writesAfterLeave = leaving.state.writes;
  pendingThreads[0].resolve(response(THREAD));
  await loadingEntry;
  assert(museState.chatLoading === false, 'the stale thread finally did not change chatLoading');
  assert(museState.chatThread === null, 'the stale thread response was not stored');
  assert(leaving.state.writes === writesAfterLeave, 'the stale thread finally did not render');
  assert(museState.chatTimer === null, 'the stale thread response did not restart the poll');
  assert(intervals.size === 0, 'the stale thread response did not restart the clock');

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
