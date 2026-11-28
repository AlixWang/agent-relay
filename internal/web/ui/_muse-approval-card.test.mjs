// Behavioural test for the R3 console approval card.
//
//   node internal/web/ui/_muse-approval-card.test.mjs
//
// The card is the last line of defence for D8/R30: deny must be first and
// focused, allow_always must never render, and a non-round association or
// ineligible turn must have no decision buttons at all.
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const mod = await import(pathToFileURL(path.join(here, 'js', 'muse.js')).href);
const {
  museState, museChatJobHTML, museChatApprovalsHTML, museApprovalCardHTML,
  museApprovalCountdown, museApprovalCardExpired,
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
  allow_once: true, deny: true, actionable: true, association: 'round',
  request_expires_at_ms: 1_900_000_100_000,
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
assert(html.includes('https://httpbin.org'), 'network origin is shown');
assert(!html.includes('/post?'), 'path/query is never rendered');
assert(!html.includes('POST httpbin.org'), 'free-text display is never rendered');
assert(html.includes('data-approval-expires="1900000100000"'), 'approval expiry is a patchable placeholder');
assert(!html.includes('1900000100000s'), 'expiry seconds do not enter the markup');
assert(html.includes('scope 键（3）'), 'scope keys are collapsible');
assert(html.includes('approval_id'), 'approval id is collapsible');

// allow_always must never reach the card, even if an older backend leaks it.
const alwaysHTML = museApprovalCardHTML({ ...base, approval_id: 'ap_always', decision_options: ['deny', 'allow_once', 'allow_always'] }, job);
assert(!alwaysHTML.includes('allow_always'), 'allow_always is filtered before rendering');
assert(alwaysHTML.includes('data-approval-act="deny"'), 'other eligible options still render');

// Session-only / unassociated cards are read-only when the Option C gates fail.
const session = museApprovalCardHTML({ ...base, approval_id: 'ap_session', association: 'session', actionable: false }, job);
assert(!session.includes('data-approval-act'), 'session-only card has no buttons');
assert(session.includes('仅同会话 · 只读'), 'session-only badge');
assert(session.includes('仅同会话关联（非工具级）'), 'read-only session card explains the session-level binding');

// A gated session-level card (Option C) IS actionable, but must say loudly
// that it is bound at session level, not at tool-call level.
const sessionActionable = museApprovalCardHTML({ ...base, approval_id: 'ap_session_ok', association: 'session', actionable: true }, job);
assert(sessionActionable.includes('data-approval-act="deny"'), 'session-level actionable card has deny');
assert(sessionActionable.includes('data-approval-act="allow_once"'), 'session-level actionable card has allow_once');
assert(sessionActionable.indexOf('data-approval-act="deny"') < sessionActionable.indexOf('data-approval-act="allow_once"'),
  'session-level card keeps deny first');
assert(sessionActionable.includes('会话级绑定 · 非工具级'), 'session-level actionable badge names the binding');
assert(!sessionActionable.includes('仅同会话 · 只读'), 'actionable session card is not labelled read-only');
assert(sessionActionable.includes('按<b>会话级</b>关联提供决策（非工具级）'), 'session-level card shows a visible non-tool-call notice');
assert(!sessionActionable.includes('allow_always'), 'session-level card never offers allow_always');
const unassociated = museApprovalCardHTML({ ...base, approval_id: 'ap_unassoc', association: 'unassociated', actionable: false }, job);
assert(!unassociated.includes('data-approval-act'), 'unassociated card has no buttons');
assert(unassociated.includes('未关联 · 只读'), 'unassociated badge');

// Eligibility is authoritative per button.
const denyOnly = museApprovalCardHTML({ ...base, approval_id: 'ap_deny', allow_once: false }, job);
assert(denyOnly.includes('data-approval-act="deny"'), 'deny eligible');
assert(!denyOnly.includes('data-approval-act="allow_once"'), 'turn_grant_eligible=false hides allow_once');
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
assert(frozenHTML.includes('对话已结束等待，审批仍在 Muse 待处理'), 'frozen copy');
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

console.log('ok muse approval card');
