// Behavioural test for the R3 console approval card.
//
//   node internal/web/ui/_muse-approval-card.test.mjs
//
// D8 still governs ordering and focus: deny must be first and focused, and a
// non-round association or ineligible card must have no decision buttons.
// The old "allow_always must never render" half of D8 was explicitly
// overturned by the user on 2026-11-29 10:54: the card now offers
// "总是允许此站点" when (and only when) upstream lists allow_always. Likewise
// allow_once no longer requires turn_grant_eligible.
import path from 'node:path';
import { readFileSync } from 'node:fs';
import { fileURLToPath, pathToFileURL } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const mod = await import(pathToFileURL(path.join(here, 'js', 'muse.js')).href);
const {
  museState, museChatJobHTML, museChatApprovalsHTML, museApprovalCardHTML,
  museApprovalCountdown, museApprovalCardExpired, museApprovalDecisionConfirm,
  museApprovalNearExpiry, isReservedChatSession, CHAT_RESERVED_SESSION_TEXT,
  patchMuseChatLiveText, resetMuseChatViewState, switchChatSession,
} = mod;

const assert = (cond, msg) => {
  if (!cond) {
    console.error('FAIL: ' + msg);
    process.exit(1);
  }
};

museState.chatPeer = 'alice';
const base = {
  approval_id: 'ap_1', status: 'pending', state: 'pending',
  method: 'POST', display: 'POST httpbin.org', path: 'https://httpbin.org',
  scope_keys: ['session_scope_id', 'message_id', 'tool_call_id'],
  decision_options: ['deny', 'allow_once'],
  turn_grant_eligible: true, turn_deny_eligible: true,
  allow_once: true, allow_always: false, deny: true, actionable: true, association: 'round',
  request_expires_at_ms: 1_900_000_100_000,
  last_observed_at_ms: 1_900_000_020_000,
  first_actionable_at_ms: 1_900_000_020_000,
};
const job = {
  chat_id: 'mc_1', status: 'waiting', text: 'hi', reply: null,
  partial_text: '', warnings: [], error: null, cancel: '',
  created_at: 1_900_000_000, updated_at: 1_900_000_010, deadline_at: 1_900_000_100,
  approvals: [base],
};

const html = museChatJobHTML(job);
assert(html.includes('Muse 运行时审批（sentinel）'), 'source label distinguishes sentinel approvals');
assert(html.includes('data-approval-act="deny"'), 'deny button rendered when eligible');
assert(html.includes('data-approval-act="allow_once"'), 'allow_once button rendered when eligible');
assert(html.indexOf('data-approval-act="deny"') < html.indexOf('data-approval-act="allow_once"'),
  'D8: deny is rendered before allow_once');
assert(html.includes('autofocus'), 'D8: the deny button carries default focus');
assert(html.includes('你正在代替成员 <b>alice</b>'), 'proxy notice names the member');
assert(html.includes('是否生效仍需 Muse 确认'), 'card notice says submission still needs Muse confirmation');
assert(!html.includes('立即生效'), 'card notice does not claim immediate effect');
assert(html.includes('https://httpbin.org'), 'network origin is shown');
assert(!html.includes('/post?'), 'path/query is never rendered');
assert(!html.includes('POST httpbin.org'), 'free-text display is never rendered');
assert(html.includes('data-approval-expires="1900000100000"'), 'approval expiry is a patchable placeholder');
assert(!html.includes('1900000100000s'), 'expiry seconds do not enter the markup');

// P0 dual deadlines: the relay job deadline and the Muse approval expiry are
// shown side by side and remain independently patchable.
assert(html.includes('中继可处理至'), 'card labels the relay process-until deadline');
assert(html.includes('Muse 审批到期'), 'card labels the upstream Muse expiry');
assert(html.includes('data-approval-relay-deadline="1900000100"'), 'relay deadline uses job.deadline_at');
assert(html.indexOf('中继可处理至') < html.indexOf('Muse 审批到期'), 'relay deadline is shown first');
assert(html.includes('data-approval-first-actionable="1900000020000"'),
  'first decidable time is rendered once for the card');
assert(html.includes('此审批自'), 'first decidable notice explains the start of the window');
assert(html.includes('data-approval-near'), 'near-expiry reminder is a patchable placeholder');
assert(museApprovalNearExpiry(1_900_000_000_000, 1_899_999_800) === true,
  'five-minute boundary and below triggers the near-expiry reminder');
assert(museApprovalNearExpiry(1_900_000_000_000, 1_899_999_000) === false,
  'well before expiry does not trigger the reminder');
assert(museApprovalNearExpiry(1_900_000_000_000, 1_900_000_100) === false,
  'an already expired approval does not get a future reminder');
assert(html.includes('scope 键（3）'), 'scope keys are collapsible');
assert(html.includes('approval_id'), 'approval id is collapsible');

// allow_always is now a first-class button when upstream lists it and the
// backend says it is allowed. Order stays deny -> allow_once -> allow_always,
// and only deny may carry autofocus.
const always = museApprovalCardHTML({
  ...base, approval_id: 'ap_always',
  decision_options: ['deny', 'allow_once', 'allow_always'], allow_always: true,
}, job);
assert(always.includes('data-approval-act="allow_always"'), 'allow_always rendered when upstream offers it');
assert(always.includes('>总是允许此站点</button>'), 'allow_always has the persistent-grant label');
const denyIdx = always.indexOf('data-approval-act="deny"');
const onceIdx = always.indexOf('data-approval-act="allow_once"');
const alwaysIdx = always.indexOf('data-approval-act="allow_always"');
assert(denyIdx >= 0 && denyIdx < onceIdx && onceIdx < alwaysIdx,
  'button order: deny -> allow_once -> allow_always');
assert((always.match(/autofocus/g) || []).length === 1, 'exactly one default-focus button');
const denyBtn = always.slice(denyIdx, always.indexOf('</button>', denyIdx));
assert(denyBtn.includes('autofocus'), 'deny, not allow_always, carries the default focus');
const alwaysBtn = always.slice(alwaysIdx, always.indexOf('</button>', alwaysIdx));
assert(!alwaysBtn.includes('autofocus'), 'allow_always must never autofocus');

// allow_always's confirmation must spell out the persistent grant and must not
// read like a one-shot allow.
const alwaysConfirm = museApprovalDecisionConfirm('allow_always', 'alice');
assert(alwaysConfirm.title.includes('总是允许此站点'), 'allow_always confirm title names the action');
assert(alwaysConfirm.body.includes('持久授权'), 'allow_always confirm says persistent grant');
assert(alwaysConfirm.body.includes('以后不再弹出审批'), 'allow_always confirm says future prompts stop');
assert(alwaysConfirm.body.includes('不是一次性允许'), 'allow_always confirm contrasts with allow_once');
assert(alwaysConfirm.danger === true, 'allow_always confirmation is marked dangerous');
for (const [name, confirm] of [
  ['allow_always', alwaysConfirm],
  ['allow_once', museApprovalDecisionConfirm('allow_once', 'alice')],
  ['deny', museApprovalDecisionConfirm('deny', 'alice')],
]) {
  assert(confirm.body.includes('确认后将提交决定并写入审计；是否生效仍需 Muse 确认。'),
    `${name} confirm says submission still needs Muse confirmation`);
  assert(!confirm.body.includes('立即生效'), `${name} confirm does not claim immediate effect`);
}
const onceConfirm = museApprovalDecisionConfirm('allow_once', 'alice');
assert(onceConfirm.body.includes('只授予本次动作'), 'allow_once confirm stays one-shot');
assert(!onceConfirm.body.includes('持久授权'), 'allow_once confirm does not claim persistence');
const denyConfirm = museApprovalDecisionConfirm('deny', 'alice');
assert(denyConfirm.danger === false && denyConfirm.body.includes('拒绝是安全侧操作'), 'deny confirmation unchanged');

// A leaked allow_always option without the server-computed per-option flag
// must not become a button (older backend snapshot / forged payload).
const alwaysFlagMissing = museApprovalCardHTML({
  ...base, approval_id: 'ap_always_flagless',
  decision_options: ['deny', 'allow_once', 'allow_always'], allow_always: false,
}, job);
assert(!alwaysFlagMissing.includes('data-approval-act="allow_always"'), 'allow_always needs its eligibility flag');

// The reverse: a stale flag without the upstream option must not add a button.
const alwaysNotOffered = museApprovalCardHTML({
  ...base, approval_id: 'ap_always_unoffered', allow_always: true,
}, job);
assert(!alwaysNotOffered.includes('data-approval-act="allow_always"'), 'allow_always must be in decision_options');

// allow_always alone is enough to make the card actionable, but a card that
// is not actionable never shows the button even if upstream offered it.
const onlyAlways = museApprovalCardHTML({
  ...base, approval_id: 'ap_only_always', deny: false, allow_once: false,
  decision_options: ['allow_always'], allow_always: true,
}, job);
assert(onlyAlways.includes('data-approval-act="allow_always"'), 'allow_always-only card is decidable');
assert(!onlyAlways.includes('data-approval-act="deny"') && !onlyAlways.includes('data-approval-act="allow_once"'),
  'allow_always-only card does not invent other buttons');
const alwaysReadOnly = museApprovalCardHTML({
  ...base, approval_id: 'ap_always_readonly',
  decision_options: ['deny', 'allow_once', 'allow_always'], allow_always: true, actionable: false,
}, job);
assert(!alwaysReadOnly.includes('data-approval-act'), 'non-actionable card hides every button, including allow_always');

// Core P1 fix: turn_grant_eligible=false no longer hides allow_once.
const noTurnGrant = museApprovalCardHTML({
  ...base, approval_id: 'ap_no_grant', turn_grant_eligible: false,
}, job);
assert(noTurnGrant.includes('data-approval-act="allow_once"'), 'allow_once does not require turn_grant_eligible');
assert(noTurnGrant.includes('data-approval-act="deny"'), 'deny still renders independently');

// Session-only / unassociated cards are read-only when the Option C gates fail.
const session = museApprovalCardHTML({ ...base, approval_id: 'ap_session', association: 'session', actionable: false }, job);
assert(!session.includes('data-approval-act'), 'session-only card has no buttons');
assert(session.includes('仅同会话 · 只读'), 'session-only badge');
assert(session.includes('仅同会话关联（非工具级）'), 'read-only session card explains the session-level binding');

// A gated session-level card (Option C) IS actionable, but must say loudly
// that it is bound at session level, not at tool-call level. All three options
// are available because the card is decidable and upstream offered them.
const sessionActionable = museApprovalCardHTML({
  ...base, approval_id: 'ap_session_ok', association: 'session', actionable: true,
  decision_options: ['deny', 'allow_once', 'allow_always'], allow_always: true,
}, job);
assert(sessionActionable.includes('data-approval-act="deny"'), 'session-level actionable card has deny');
assert(sessionActionable.includes('data-approval-act="allow_once"'), 'session-level actionable card has allow_once');
assert(sessionActionable.includes('data-approval-act="allow_always"'), 'session-level actionable card has allow_always');
assert(sessionActionable.indexOf('data-approval-act="deny"') < sessionActionable.indexOf('data-approval-act="allow_once"') &&
  sessionActionable.indexOf('data-approval-act="allow_once"') < sessionActionable.indexOf('data-approval-act="allow_always"'),
  'session-level card keeps deny -> allow_once -> allow_always order');
assert(sessionActionable.includes('会话级绑定 · 非工具级'), 'session-level actionable badge names the binding');
assert(!sessionActionable.includes('仅同会话 · 只读'), 'actionable session card is not labelled read-only');
assert(sessionActionable.includes('按<b>会话级</b>关联提供决策（非工具级）'), 'session-level card shows a visible non-tool-call notice');
const unassociated = museApprovalCardHTML({ ...base, approval_id: 'ap_unassoc', association: 'unassociated', actionable: false }, job);
assert(!unassociated.includes('data-approval-act'), 'unassociated card has no buttons');
assert(unassociated.includes('未关联 · 只读'), 'unassociated badge');

// Eligibility is authoritative per button.
const denyOnly = museApprovalCardHTML({ ...base, approval_id: 'ap_deny', allow_once: false }, job);
assert(denyOnly.includes('data-approval-act="deny"'), 'deny eligible');
assert(!denyOnly.includes('data-approval-act="allow_once"'), 'allow_once=false hides allow_once');
assert(!denyOnly.includes('data-approval-act="allow_always"'), 'missing allow_always option hides allow_always');
const allowOnly = museApprovalCardHTML({ ...base, approval_id: 'ap_allow', deny: false }, job);
assert(allowOnly.includes('data-approval-act="allow_once"'), 'allow_once eligible');
assert(!allowOnly.includes('data-approval-act="deny"'), 'turn_deny_eligible=false hides deny');
const neither = museApprovalCardHTML({ ...base, approval_id: 'ap_none', allow_once: false, deny: false }, job);
assert(!neither.includes('data-approval-act'), 'both ineligible means no buttons');

// Expired approvals are read-only even if a stale payload still says pending.
const expired = museApprovalCardHTML({ ...base, approval_id: 'ap_expired', state: 'expired', actionable: false }, job);
assert(!expired.includes('data-approval-act'), 'expired card has no decision buttons');
assert(expired.includes('审批已过期'), 'expired card explains the read-only state');

// In-flight submit disables every button without changing the job signature.
museState.chatApprovalBusy = { ap_1: true };
const busyHTML = museChatJobHTML(job);
assert(busyHTML.includes('data-approval-act="deny"') && busyHTML.includes('disabled'), 'submitting disables buttons');
museState.chatApprovalBusy = {};

// Terminal job freezes the card; it is kept, not deleted, and has no buttons.
const frozenJob = { ...job, status: 'timeout', approvals: [{ ...base, frozen: true, actionable: false }] };
const frozenHTML = museChatJobHTML(frozenJob);
assert(frozenHTML.includes('中继已停止等待。上次查看时此审批待处理，请到成员 Muse 核对；不要连续重发。'),
  'frozen copy says the last observation was pending and upstream state is unknown');
assert(!frozenHTML.includes('审批仍在 Muse 待处理'),
  'frozen copy never asserts the approval is still pending in Muse');
assert(frozenHTML.includes('最后一次成功观察'), 'frozen card shows the last successful observation time');
assert(!frozenHTML.includes('data-approval-act'), 'frozen card has no decision buttons');

// 2xx-only language: submitted must not claim the decision took effect.
const submitted = museApprovalCardHTML({ ...base, approval_id: 'ap_sub', state: 'submitted', actionable: false }, job);
assert(submitted.includes('决策已提交，等待确认'), 'submitted copy avoids claiming effect');
const unconfirmed = museApprovalCardHTML({ ...base, approval_id: 'ap_unc', state: 'unconfirmed', status_changed: true }, job);
assert(unconfirmed.includes('决策已生效，但未见 agent 继续'), 'status-changed unconfirmed copy');
const unconfirmedNoChange = museApprovalCardHTML({ ...base, approval_id: 'ap_unc2', state: 'unconfirmed' }, job);
assert(unconfirmedNoChange.includes('决策已提交，状态未确认'), 'no-change unconfirmed copy');

assert(museChatApprovalsHTML({ chat_id: 'mc_none' }) === '', 'no approvals renders nothing');
assert(museApprovalCountdown(1_900_000_000_000, 1_899_999_940) === '1 分钟', 'approval countdown minutes');
assert(museApprovalCountdown(1_900_000_000_000, 1_900_000_100) === '已过期', 'approval countdown expired');

// Live expiry backstop: a cached card uses the absolute upstream timestamp.
assert(museApprovalCardExpired({ request_expires_at_ms: 1_900_000_000_000 }, 1_900_000_000_000) === true,
  'expiry at the exact timestamp is expired');
assert(museApprovalCardExpired({ request_expires_at_ms: 1_900_000_000_000 }, 1_899_999_999_999) === false,
  'one millisecond before expiry is still actionable');
assert(museApprovalCardExpired({ request_expires_at_ms: 0 }) === false,
  'missing expiry is not treated as expired');
const staleExpired = museApprovalCardHTML({ ...base, approval_id: 'ap_live_exp', request_expires_at_ms: 1_899_999_000_000 }, job);
assert(staleExpired.includes('data-approval-act="deny"'),
  'server eligibility is authoritative in rendered markup (live tick disables it)');

// P2 reserved word: only the exact literal is reserved; a real side chat with
// different casing must still be allowed, and the shared copy is the one the
// dropdown, manual input and send path all show.
assert(isReservedChatSession('main') === true, 'literal main is reserved');
assert(isReservedChatSession(' main ') === true, 'trimmed literal main is reserved');
assert(isReservedChatSession('Main') === false, 'only the exact literal is reserved');
assert(isReservedChatSession('s_main') === false, 'a real side chat id is not reserved');
assert(CHAT_RESERVED_SESSION_TEXT.includes('主聊天请选择主聊天项') &&
  CHAT_RESERVED_SESSION_TEXT.includes('side chat 请填实际 ID'), 'reserved copy is shared');

// Medium 8: the near-expiry banner is only rendered for a pending, associated,
// decidable card. Submitted / confirmed / unassociated cards have no banner to
// pop, so they cannot tell the operator to "go check Muse" under this label.
assert(html.includes('data-approval-near'), 'pending decidable card renders the near-expiry banner');
assert(!museApprovalCardHTML({ ...base, approval_id: 'ap_submitted', state: 'submitted', actionable: false }, job)
  .includes('data-approval-near'), 'submitted card must not render the near-expiry banner');
assert(!museApprovalCardHTML({ ...base, approval_id: 'ap_unbound_near', association: 'unassociated', actionable: false }, job)
  .includes('data-approval-near'), 'unassociated card must not render the near-expiry banner');
assert(!museApprovalCardHTML({ ...base, approval_id: 'ap_dispatch_near', submission_dispatched: true }, job)
  .includes('data-approval-near'), 'in-flight decision must not render the near-expiry banner');

// High 3 + Medium 8: drive the actual per-second tick with two distinct
// deadlines. The relay deadline is Unix seconds (data-approval-relay-deadline)
// and the Muse expiry is Unix milliseconds; neither may be interpreted as the
// other, and the tick must keep running after the job is frozen.
const toastChildren = [];
const fakeToastContainer = { appendChild: (el) => toastChildren.push(el) };
const fakeElements = {
  toasts: fakeToastContainer,
};
const priorDocument = globalThis.document;
const realSetTimeout = globalThis.setTimeout;
globalThis.setTimeout = () => 0;
globalThis.document = {
  getElementById: (id) => fakeElements[id] || null,
  createElement: () => ({
    className: '', innerHTML: '',
    classList: { add() {} }, remove() {}, querySelector: () => ({}),
  }),
};

function tickCard({ id, relay, expires, first, buttons }) {
  const relayEl = { dataset: { approvalRelayDeadline: String(relay) }, textContent: '' };
  const expiryEl = { dataset: { approvalExpires: String(expires) }, textContent: '' };
  const firstEl = { dataset: { approvalFirstActionable: String(first) }, textContent: '' };
  const nearLeft = { textContent: '' };
  const nearEl = {
    hidden: true,
    querySelector: (sel) => (sel === '[data-approval-near-left]' ? nearLeft : null),
  };
  const card = {
    dataset: { approvalId: id },
    querySelector: (sel) => ({
      '[data-approval-expires]': expiryEl,
      '[data-approval-relay-deadline]': relayEl,
      '[data-approval-near]': nearEl,
      '[data-approval-first-actionable]': firstEl,
    })[sel] || null,
    querySelectorAll: (sel) => (sel === 'button[data-approval-act]' ? buttons : []),
  };
  buttons.forEach((b) => { b.closest = () => card; });
  const stream = {
    querySelectorAll: (sel) => {
      if (sel === '.mchat-approval-card') return [card];
      if (sel === '.mchat-countdown' || sel === '[data-chat-draft]') return [];
      return [];
    },
  };
  return { stream, relayEl, expiryEl, nearEl, nearLeft, buttons };
}

museState.chatApprovalAnnounced = {};
museState.chatApprovalNearWarned = {};

// relay: 1_900_000_100 seconds = 100s after the base; expiry: 1_900_000_200_000ms
// = 200s after the base. The old code passed the seconds value to a
// millisecond-based countdown, which showed "已过期" at t+50 while 50s remained.
const dual = tickCard({
  id: 'ap_dual', relay: 1_900_000_100, expires: 1_900_000_200_000,
  first: 1_899_999_900_000,
  buttons: [{ dataset: { approvalId: 'ap_dual', approvalAct: 'deny' }, disabled: false }],
});
patchMuseChatLiveText(dual.stream, [], 1_900_000_050);
assert(dual.relayEl.textContent === '50s', `relay countdown at t+50 is ${dual.relayEl.textContent}, want 50s`);
assert(dual.expiryEl.textContent === '2 分钟', `expiry countdown at t+50 is ${dual.expiryEl.textContent}`);
assert(toastChildren.some((t) => t.innerHTML.includes('现在可决策')),
  'first decidable toast fired on the actual tick');
const toastsAfterFirst = toastChildren.length;

patchMuseChatLiveText(dual.stream, [], 1_900_000_090);
assert(dual.relayEl.textContent === '10s', `relay countdown at t+90 is ${dual.relayEl.textContent}, want 10s`);
assert(dual.expiryEl.textContent === '1 分钟', `expiry countdown at t+90 is ${dual.expiryEl.textContent}`);
assert(toastChildren.length === toastsAfterFirst, 'first decidable toast does not repeat on a later tick');

// After the job deadline the relay clock says stopped, while the Muse expiry
// keeps ticking (the card is frozen but the absolute upstream expiry remains).
patchMuseChatLiveText(dual.stream, [], 1_900_000_110);
assert(dual.relayEl.textContent === '已停止等待', 'relay clock reports the end of the job wait');
assert(dual.expiryEl.textContent === '1 分钟', 'Muse expiry keeps counting after the job wait ended');

// Medium 8: the near-expiry toast fires for an eligible pending card, once.
museState.chatApprovalAnnounced = {};
museState.chatApprovalNearWarned = {};
const nearTick = tickCard({
  id: 'ap_near', relay: 1_900_000_100, expires: 1_900_000_400_000, first: 0,
  buttons: [{ dataset: { approvalId: 'ap_near', approvalAct: 'deny' }, disabled: false }],
});
const beforeNearToasts = toastChildren.length;
patchMuseChatLiveText(nearTick.stream, [], 1_900_000_150);
assert(nearTick.nearEl.hidden === false, 'near-expiry banner is shown inside the five-minute window');
assert(toastChildren.length === beforeNearToasts + 1, 'near-expiry toast fired once');
assert(toastChildren[toastChildren.length - 1].innerHTML.includes('临近 Muse 到期'), 'near-expiry toast names the clock');
patchMuseChatLiveText(nearTick.stream, [], 1_900_000_151);
assert(toastChildren.length === beforeNearToasts + 1, 'near-expiry toast is not repeated on the next tick');

// Medium 8: an expired, just-disabled button must not count as "now decidable".
museState.chatApprovalAnnounced = {};
const beforeExpiredToasts = toastChildren.length;
const expiredTick = tickCard({
  id: 'ap_just_expired', relay: 1_900_000_100, expires: 1_900_000_090_000,
  first: 1_899_999_900_000,
  buttons: [{ dataset: { approvalId: 'ap_just_expired', approvalAct: 'deny' }, disabled: false }],
});
patchMuseChatLiveText(expiredTick.stream, [], 1_900_000_100);
assert(expiredTick.buttons[0].disabled === true, 'expired card buttons are disabled by the tick');
assert(!museState.chatApprovalAnnounced.ap_just_expired, 'expired disabled button must not be announced');
assert(toastChildren.length === beforeExpiredToasts, 'no first-decidable toast for an expired card');

// Medium 8: the once-per-approval tables survive a route re-entry in the same
// tab; only a full reload clears them.
museState.chatApprovalAnnounced = { ap_dual: true };
museState.chatApprovalNearWarned = { ap_dual: true };
museState.chatApprovalBusy = { ap_dual: true };
museState.chatApprovalError = { ap_dual: 'old' };
resetMuseChatViewState();
assert(museState.chatApprovalAnnounced.ap_dual === true, 'first-decidable dedup survives route re-entry');
assert(museState.chatApprovalNearWarned.ap_dual === true, 'near-expiry dedup survives route re-entry');
assert(museState.chatApprovalBusy.ap_dual === undefined, 'route reset still clears in-flight button state');
assert(museState.chatApprovalError.ap_dual === undefined, 'route reset still clears per-card errors');

globalThis.document = priorDocument;
globalThis.setTimeout = realSetTimeout;

// Low 9: the manual session field's error must be visible inside the settings
// dialog, not behind it on the conversation page.
const indexHTML = readFileSync(path.join(here, 'index.html'), 'utf8');
assert(indexHTML.includes('id="mchatSettingsErr"'), 'settings dialog carries its own error element');
const pageErr = { textContent: '', hidden: true };
const modalErr = { textContent: '', hidden: true };
const sessionSelect = { value: '' };
globalThis.document = {
  getElementById: (id) => ({
    mchatErr: pageErr, mchatSettingsErr: modalErr, mchatSession: sessionSelect,
  })[id] || null,
};
museState.chatSession = '';
assert(switchChatSession('main', true) === false, 'manual main is rejected');
assert(modalErr.textContent.includes('主聊天请选择主聊天项'), 'manual main error is shown in the dialog');
assert(modalErr.hidden === false, 'dialog error is visible');
assert(pageErr.textContent === '' && pageErr.hidden === true, 'manual error is not written behind the dialog');
assert(switchChatSession('bad/id', true) === false, 'manual invalid id is rejected');
assert(modalErr.textContent.includes('只接受 1–128'), 'invalid id error is shown in the dialog');
globalThis.document = priorDocument;

console.log('ok muse approval card');
