// Work queue page: the attention-first view over projected tickets.
import { api } from './api.js';
import { $, esc, icon, ago, fmtTime, renderPager, toast, confirmAction } from './utils.js';
import { viewThread } from './threads.js';

export const workState = {
  filter: 'attention', // attention | working | done | all
  q: '',
  page: 1,
  pageSize: 20,
};

// Labels/tones are presentation only. Ordering comes from the server
// (internal/stages.OrderCase) so this table must never define a weight.
export const STAGE_META = {
  'person/approval': { label: '待审批', tone: 'warn' },
  'person/answer': { label: '待答复', tone: 'warn' },
  'person/review': { label: '待验收', tone: 'warn' },
  'person/blocked': { label: '已阻塞', tone: 'bad' },
  'person/dep_failed': { label: '依赖失败', tone: 'bad' },
  'person/circuit_broken': { label: '已熔断', tone: 'bad' },
  'person/failed': { label: '已失败', tone: 'bad' },
  'person/offline': { label: '执行者离线', tone: 'bad' },
  working: { label: '进行中', tone: 'brand' },
  idle: { label: '等待触发', tone: 'mono' },
  queued: { label: '排队中', tone: 'mono' },
  waiting_deps: { label: '等待依赖', tone: 'mono' },
  done: { label: '已完成', tone: 'ok' },
  cancelled: { label: '已取消', tone: 'mono' },
};

export function stageMeta(stage) {
  return STAGE_META[stage] || { label: stage || '未知', tone: 'mono' };
}

const LIVENESS_META = {
  live: { label: '存活', tone: 'ok' },
  exited: { label: '已退出', tone: 'mono' },
  unverifiable: { label: '不可确认', tone: 'warn' },
};

export function livenessMeta(value) {
  return LIVENESS_META[value] || { label: value || '未知', tone: 'mono' };
}

const DECISION_GATE_META = {
  none: { label: '', tone: 'mono' },
  pending: { label: '待决策', tone: 'warn' },
  approved: { label: '已批准', tone: 'ok' },
  rejected: { label: '已拒绝', tone: 'bad' },
};

export function decisionGateMeta(value) {
  return DECISION_GATE_META[value || 'none'] || { label: value, tone: 'mono' };
}

export function formatDepsSummary(ticket) {
  if (!ticket) return '无依赖';
  const count = Array.isArray(ticket.deps) ? ticket.deps.length : 0;
  const state = ticket.deps_state || 'ready';
  if (!count) return state === 'ready' ? '无依赖' : `依赖 ${state}`;
  return `依赖 ${count} · ${state}`;
}

export function workFilterParams(filter = workState.filter, q = workState.q) {
  const params = new URLSearchParams();
  switch (filter) {
    case 'attention':
      params.set('stage', 'attention');
      break;
    case 'working':
      params.set('stage', 'working');
      break;
    case 'done':
      params.set('state', 'done');
      break;
    default:
      break;
  }
  if (q) params.set('q', q);
  return params;
}

let timer = null;

function emptyText() {
  if (workState.q) return '没有匹配的工作项';
  if (workState.filter === 'attention') return '没有需要你处理的工作';
  if (workState.filter === 'done') return '还没有已完成的工作';
  return '暂无工作项';
}

export async function refreshWork() {
  const table = $('workTable');
  if (!table) return;
  const tbody = table.querySelector('tbody');
  if (!tbody) return;
  tbody.innerHTML = `<tr class="skel"><td colspan="5"><i></i></td></tr>`;

  const params = workFilterParams();
  params.set('page', String(workState.page));
  params.set('page_size', String(workState.pageSize));
  try {
    const r = await api('/admin/tickets?' + params.toString());
    if (!r.ready) {
      tbody.innerHTML = `<tr><td colspan="5" class="empty-td"><div class="empty">${icon('clock')}<p>正在建立工作项索引…</p></div></td></tr>`;
      renderPager($('workPager'), { total: 0, page: 1, pageSize: workState.pageSize });
      await refreshRuns();
      return;
    }
    const items = r.items || [];
    if (!items.length) {
      tbody.innerHTML = `<tr><td colspan="5" class="empty-td"><div class="empty">${icon('ok')}<p>${esc(emptyText())}</p></div></td></tr>`;
      renderPager($('workPager'), { total: 0, page: 1, pageSize: workState.pageSize });
      await refreshWorkCounts();
      await refreshRuns();
      return;
    }
    tbody.innerHTML = items.map((t) => {
      const meta = stageMeta(t.effective_stage || t.stage);
      const live = livenessMeta(t.liveness);
      const gate = decisionGateMeta(t.decision_gate);
      const offline = t.assignee_online === false ? `<span class="badge bad xs">${icon('alert', 'xs')}离线</span>` : '';
      const gateBadge = t.decision_gate && t.decision_gate !== 'none'
        ? `<span class="badge ${gate.tone} xs">${esc(gate.label)}</span>` : '';
      const liveBadge = t.liveness
        ? `<span class="badge ${live.tone} xs" title="${esc(t.liveness_reason || '')}">${esc(live.label)}</span>`
        : '';
      const circuitBadge = t.circuit_broken ? `<span class="badge bad xs">${icon('alert', 'xs')}已熔断</span>` : '';
      const runBits = [];
      if (t.run_id) runBits.push(`run ${esc(t.run_id)}`);
      if (t.depth > 0) runBits.push(`depth ${esc(t.depth)}`);
      runBits.push(esc(formatDepsSummary(t)));
      const gateActions = t.decision_gate === 'pending'
        ? `<button class="btn btn-primary btn-xs" data-gate="approve" data-ticket="${esc(t.id)}">${icon('ok', 'xs')}批准</button>
           <button class="btn btn-ghost btn-xs" data-gate="reject" data-ticket="${esc(t.id)}">${icon('err', 'xs')}拒绝</button>`
        : '';
      const reopenAction = t.circuit_broken
        ? `<button class="btn btn-outline btn-xs" data-reopen="${esc(t.id)}">${icon('refresh', 'xs')}重开</button>`
        : '';
      return `<tr class="clickable" data-root="${esc(t.thread_root)}" data-stage-tone="${esc(meta.tone)}">
        <td>
          <div class="work-summary">
            <strong title="${esc(t.last_preview || '')}">${esc(t.last_preview || '（无消息）')}</strong>
            <small>#${esc(t.id)} · ${runBits.join(' · ')}</small>
          </div>
        </td>
        <td>
          <div class="member-cell">
            <span>${esc(t.requester)}</span>
            <span class="muted">→</span>
            <span>${esc(t.assignee)}</span>
            ${offline}
          </div>
        </td>
        <td>
          <div class="work-badges">
            <span class="badge ${meta.tone}">${esc(meta.label)}</span>
            ${gateBadge}${circuitBadge}${liveBadge}
          </div>
        </td>
        <td>
          <div class="time-cell">
            <span>${esc(ago(t.updated_at))}</span>
            <small class="muted">${fmtTime(t.updated_at)}</small>
          </div>
        </td>
        <td class="td-actions">
          <div class="work-actions">
            ${gateActions}${reopenAction}
            <button class="btn btn-ghost btn-xs" data-view-work="${esc(t.thread_root)}">${icon('eye', 'xs')}查看线程</button>
            <button class="btn btn-ghost btn-xs" data-view-logs="${esc(t.thread_root)}">${icon('terminal', 'xs')}日志</button>
          </div>
        </td>
      </tr>`;
    }).join('');

    tbody.querySelectorAll('tr[data-root]').forEach((tr) => {
      tr.onclick = (e) => {
        if (e.target.closest('button')) return;
        viewThread(tr.dataset.root);
      };
    });
    tbody.querySelectorAll('button[data-view-work]').forEach((btn) => {
      btn.onclick = () => viewThread(btn.dataset.viewWork);
    });
    tbody.querySelectorAll('button[data-view-logs]').forEach((btn) => {
      btn.onclick = () => {
        location.hash = '#logs?thread=' + encodeURIComponent(btn.dataset.viewLogs);
      };
    });
    tbody.querySelectorAll('button[data-gate]').forEach((btn) => {
      btn.onclick = async (e) => {
        e.stopPropagation();
        try {
          await api('/admin/tickets/' + encodeURIComponent(btn.dataset.ticket) + '/decision-gate', {
            method: 'POST',
            body: JSON.stringify({ action: btn.dataset.gate, reason: 'console ' + btn.dataset.gate }),
          });
          toast(btn.dataset.gate === 'approve' ? '已批准决策' : '已拒绝决策', 'ok');
          refreshWork();
        } catch (err) {
          toast('决策失败：' + err.message, 'bad');
        }
      };
    });
    tbody.querySelectorAll('button[data-reopen]').forEach((btn) => {
      btn.onclick = async (e) => {
        e.stopPropagation();
        try {
          await api('/admin/tickets/' + encodeURIComponent(btn.dataset.reopen) + '/reopen', {
            method: 'POST',
            body: JSON.stringify({}),
          });
          toast('工单已重开', 'ok');
          refreshWork();
        } catch (err) {
          toast('重开失败：' + err.message, 'bad');
        }
      };
    });
    renderPager($('workPager'), {
      total: r.total || 0,
      page: r.page || 1,
      pageSize: r.page_size || workState.pageSize,
      onPage: (p) => { workState.page = p; refreshWork(); },
    });
    await refreshWorkCounts();
    await refreshRuns();
  } catch (e) {
    if (e.status === 401) return;
    tbody.innerHTML = `<tr><td colspan="5" class="empty-td"><div class="empty">${icon('alert')}<p>工作台加载失败：${esc(e.message)}</p></div></td></tr>`;
    toast('工作台加载失败：' + e.message, 'bad');
  }
}

async function refreshWorkCounts() {
  try {
    const [attention, open] = await Promise.all([
      api('/admin/attention?page_size=1'),
      api('/admin/tickets?state=open&page_size=1'),
    ]);
    const counts = attention.counts || {};
    const totalAttention = Object.entries(counts)
      .filter(([k]) => k.startsWith('person/'))
      .reduce((n, [, v]) => n + (v || 0), 0);
    setText('workAttention', totalAttention);
    $('workAttention')?.closest('.stat')?.classList.toggle('is-pulse', totalAttention > 0);
    setText('workWorking', counts.working || 0);
    setText('workOpen', open.total || 0);
    setText('workFcAttention', totalAttention);
    const navWork = $('navWork');
    if (navWork) {
      navWork.textContent = totalAttention > 0 ? totalAttention : '';
      navWork.hidden = totalAttention === 0;
    }
  } catch (_) {
    // Counts are decoration; the list above is the source of truth.
  }
}

function setText(id, value) {
  const el = $(id);
  if (el) el.textContent = value;
}

export async function refreshRuns() {
  const box = $('workRuns');
  if (!box) return;
  try {
    const r = await api('/admin/runs?page=1&page_size=10');
    const items = r.items || [];
    if (!items.length) {
      box.innerHTML = '<p class="muted xs">暂无 Run</p>';
      return;
    }
    box.innerHTML = items.map((run) => {
      const cancel = run.status === 'active'
        ? `<button class="btn btn-ghost btn-xs" data-run-cancel="${esc(run.id)}">${icon('x', 'xs')}取消</button>`
        : '';
      return `<div class="member-cell" style="justify-content:space-between;padding:6px 0;border-bottom:1px solid var(--border-soft);overflow-wrap:anywhere">
        <span><b class="mono">${esc(run.id)}</b> <span class="muted xs">${esc(run.objective || '（无目标）')} · ${esc(run.coordinator)}</span></span>
        <span><span class="badge ${run.status === 'active' ? 'warn' : (run.status === 'failed' ? 'bad' : 'mono')} xs">${esc(run.status)}</span>
        <button class="btn btn-ghost btn-xs" data-run-view="${esc(run.id)}">${icon('eye', 'xs')}DAG</button>${cancel}</span>
      </div>`;
    }).join('');
    box.querySelectorAll('button[data-run-view]').forEach((btn) => {
      btn.onclick = () => showRun(btn.dataset.runView);
    });
    box.querySelectorAll('button[data-run-cancel]').forEach((btn) => {
      btn.onclick = async () => {
        if (!(await confirmAction({ body: '取消这个 Run？所有 open ticket 将关闭。' }))) return;
        try {
          await api('/admin/runs/' + encodeURIComponent(btn.dataset.runCancel) + '/cancel', { method: 'POST' });
          toast('Run 已取消', 'ok');
          refreshWork();
        } catch (err) {
          toast('取消失败：' + err.message, 'bad');
        }
      };
    });
  } catch (err) {
    box.innerHTML = `<p class="muted xs">Run 加载失败：${esc(err.message)}</p>`;
  }
}

async function showRun(id) {
  const box = $('runDetail');
  if (!box) return;
  box.hidden = false;
  box.innerHTML = '<p class="muted xs">加载中…</p>';
  try {
    const r = await api('/admin/runs/' + encodeURIComponent(id));
    const tickets = (r.tickets || []).map((t) => {
      const meta = stageMeta(t.effective_stage || t.stage);
      return `<li>#${esc(t.id)} <span class="badge ${meta.tone} xs">${esc(meta.label)}</span>
        <span class="muted xs">${esc(t.assignee)} · ${esc(formatDepsSummary(t))} · ${esc(livenessMeta(t.liveness).label)}</span></li>`;
    }).join('');
    const deps = (r.deps || []).map((d) => `<li class="muted xs">${esc(d.ticket_id)} → ${esc(d.depends_on_ticket_id)} (${esc(d.condition)})</li>`).join('');
    box.innerHTML = `<div class="panel-bar"><b class="mono">${esc(id)}</b><button class="btn btn-ghost btn-xs" data-run-close>关闭</button></div>
      <ul class="plain-list">${tickets || '<li class="muted xs">无 ticket</li>'}</ul>
      <div class="muted xs" style="margin-top:6px">DAG 边</div><ul class="plain-list">${deps || '<li class="muted xs">无依赖</li>'}</ul>`;
    const close = box.querySelector('[data-run-close]');
    if (close) close.onclick = () => { box.hidden = true; box.innerHTML = ''; };
  } catch (err) {
    box.innerHTML = `<p class="muted xs">Run 加载失败：${esc(err.message)}</p>`;
  }
}

export function stopWork() {
  if (timer) {
    clearInterval(timer);
    timer = null;
  }
}

export function initWork() {
  const seg = $('workSeg');
  if (seg) {
    seg.querySelectorAll('button[data-v]').forEach((btn) => {
      btn.onclick = () => {
        seg.querySelectorAll('button').forEach((b) => b.classList.remove('on'));
        btn.classList.add('on');
        workState.filter = btn.dataset.v;
        workState.page = 1;
        refreshWork();
      };
    });
  }
  const search = $('workQ');
  if (search) {
    let debounce = null;
    search.oninput = () => {
      clearTimeout(debounce);
      debounce = setTimeout(() => {
        workState.q = search.value.trim();
        workState.page = 1;
        refreshWork();
      }, 300);
    };
  }
  const refresh = $('workRefresh');
  if (refresh) refresh.onclick = () => refreshWork();
  const runsRefresh = $('workRunsRefresh');
  if (runsRefresh) runsRefresh.onclick = () => refreshRuns();
  const auto = $('workAuto');
  if (auto) {
    auto.onchange = () => {
      stopWork();
      if (auto.checked) timer = setInterval(refreshWork, 10000);
    };
  }
}
