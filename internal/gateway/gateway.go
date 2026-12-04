// Package gateway is the HTTP entry point (DESIGN §4.1).
// Routes protocol + admin APIs, enforces body limits, uniform errors,
// per-identity auth binding, and version negotiation. No business logic.
package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlixWang/agent-relay/internal/agentlog"
	"github.com/AlixWang/agent-relay/internal/auth"
	"github.com/AlixWang/agent-relay/internal/config"
	"github.com/AlixWang/agent-relay/internal/effects"
	"github.com/AlixWang/agent-relay/internal/guard"
	"github.com/AlixWang/agent-relay/internal/mcpgateway"
	"github.com/AlixWang/agent-relay/internal/muse"
	"github.com/AlixWang/agent-relay/internal/presence"
	"github.com/AlixWang/agent-relay/internal/prompts"
	"github.com/AlixWang/agent-relay/internal/queue"
	"github.com/AlixWang/agent-relay/internal/resources"
	"github.com/AlixWang/agent-relay/internal/store"
	"github.com/AlixWang/agent-relay/internal/stream"
	"github.com/AlixWang/agent-relay/internal/verify"
	"github.com/AlixWang/agent-relay/internal/web"
	"github.com/AlixWang/agent-relay/internal/work"
	"golang.org/x/crypto/bcrypt"
)

// receiverRev is the receiver source revision (DESIGN §8.9), baked at release
// time: -ldflags "-X .../internal/gateway.receiverRev=<hash of cmd/relay-tail>".
// It changes only when the receiver code changes, which is what makes the
// client_update nudge meaningful. Empty in dev builds (never nudge).
var receiverRev string

// ReceiverRev returns the baked receiver revision ("" for dev builds).
func ReceiverRev() string { return receiverRev }

// Server bundles all dependencies for HTTP handlers.
type Server struct {
	cfg         *config.Config
	st          store.Store
	auth        *auth.Service
	guard       *guard.Guard
	queue       *queue.Service
	presence    *presence.Service
	verify      *verify.Service
	stream      *stream.Hub
	adminStream *stream.AdminHub
	preAuth     *preAuthGate
	muse        *muse.Service
	work        *work.Service
	effects     *effects.Worker
	agentLogs   *agentlog.Ingestor
	resources   *resources.Service
	mcp         *mcpgateway.Server

	adminHash []byte
	mu        sync.Mutex

	// Receipt and idempotency counters (Phase 4/5 health).
	receiptTotal  atomic.Int64
	receiptCodes  sync.Map // code -> *atomic.Int64
	idemReplays   atomic.Int64
	idemConflicts atomic.Int64
	idemMu        sync.Mutex
	idemLocks     map[string]*idemLock

	resourceNotifyMu sync.Mutex
	resourceNotifyAt map[string]int64
	// Update jobs live on disk (update-jobs/), not here: the helper
	// restarts this process mid-job. See internal/gateway/update.go.

	serverAddr string // advertised in prompts, e.g. http://100.x.y.z:18789
}

func New(cfg *config.Config, st store.Store, au *auth.Service, q *queue.Service,
	p *presence.Service, v *verify.Service, serverAddr string) *Server {
	return &Server{
		cfg: cfg, st: st, auth: au, queue: q,
		presence: p, verify: v,
		agentLogs:        agentlog.New(st, cfg.AgentLogRatePerMinute, cfg.AgentLogMaxRowsPerPeer),
		serverAddr:       serverAddr,
		preAuth:          newPreAuthGate(cfg.MaxPreAuthPerIP, cfg.MaxPreAuthFailsPerMin),
		resourceNotifyAt: map[string]int64{},
		idemLocks:        map[string]*idemLock{},
	}
}

// SetStream wires the SSE fan-out hub (DESIGN §4.4b). Kept separate from
// New so existing construction sites don't change signature. Nil hub
// disables push: Publish calls become no-ops.
func (s *Server) SetStream(h *stream.Hub) { s.stream = h }

// SetAdminStream wires the operator event stream (GET /admin/events/stream).
// Nil keeps the route at 503 and every publish a no-op.
func (s *Server) SetAdminStream(h *stream.AdminHub) { s.adminStream = h }

// SetMuse wires the optional Muse authorization/keepalive service (DESIGN
// §4.9). Nil keeps the feature off: the admin routes answer 503 and peers get
// no Muse summary.
func (s *Server) SetMuse(m *muse.Service) { s.muse = m }

// SetWork wires the read-only work-item projection (docs/SUPERAGENT.md).
// Nil keeps the work routes at 503; core message paths are unaffected.
func (s *Server) SetWork(w *work.Service) { s.work = w }

// SetEffects wires the durable side-effect worker's health view.
func (s *Server) SetEffects(fx *effects.Worker) { s.effects = fx }

// notifyPeers wakes only the named peers (ADR-0008). A direct message must
// not make every idle receiver re-query the database.
func (s *Server) notifyPeers(peers ...string) {
	if s.stream != nil {
		s.stream.NotifyPeers(peers...)
	}
}

// notifyMessageTargets is the precise wake-up rule for a stored message:
//
//   - "*" wakes everyone (broadcast is genuinely for everyone);
//   - a room wakes its members (DB error falls back to everyone: missing a
//     wake-up is worse than an extra query);
//   - a direct target wakes the recipient plus every open-ticket subscriber
//     of the thread except the sender, so context subscriptions see replies
//     without a broadcast storm.
func (s *Server) notifyMessageTargets(to, rootID, sender string) {
	if s.stream == nil {
		return
	}
	switch {
	case to == "*":
		s.stream.NotifyAll()
	case strings.HasPrefix(to, "grp_"):
		members, err := s.st.ListRoomMembers(to)
		if err != nil {
			s.stream.NotifyAll()
			return
		}
		peers := make([]string, 0, len(members))
		for _, m := range members {
			peers = append(peers, m.PeerID)
		}
		s.notifyPeers(peers...)
	default:
		targets := []string{to}
		if rootID != "" {
			if subs, err := s.st.SubscribedAssigneesByThread(rootID); err == nil {
				for _, p := range subs {
					if p != sender && p != to {
						targets = append(targets, p)
					}
				}
			}
		}
		s.notifyPeers(targets...)
	}
}

// NotifyTaskUnblocked is the work service's post-commit DAG hook: wake the
// assignee's stream, publish a console event, and optionally warm-wake Muse.
// It is exported so cmd/agent-relay can wire it without the work package
// importing the gateway (which would be an import cycle).
func (s *Server) NotifyTaskUnblocked(ticketID int64, assignee, threadRoot string) {
	s.notifyPeers(assignee)
	s.notifyAdminEvent("ticket.updated", map[string]any{
		"id": ticketID, "assignee": assignee, "thread": threadRoot, "deps_state": "ready",
	})
	if s.muse != nil && assignee != "" && assignee != "*" && assignee != "@pool" &&
		assignee != auth.OperatorID && assignee != auth.SystemID && !strings.HasPrefix(assignee, "grp_") {
		s.muse.MaybeWakeForTask(assignee)
	}
}

// notifyWork pokes the ticket projector so a new message becomes a work item
// in milliseconds instead of waiting for its 2s fallback tick.
func (s *Server) notifyWork() {
	if s.work != nil {
		s.work.Notify()
	}
}

// notifyAdminEvent publishes one operator-only console event. Assistants
// never see this stream.
func (s *Server) notifyAdminEvent(event string, data map[string]any) {
	if s.adminStream == nil {
		return
	}
	s.adminStream.Publish(stream.AdminEvent{Event: event, Data: data, Ts: time.Now().Unix()})
}

func (s *Server) SetGuard(g *guard.Guard) { s.guard = g }

// AgentLogs exposes the log ingestor so main can wire secret redaction
// (DESIGN §4.12, P4).
func (s *Server) AgentLogs() *agentlog.Ingestor { return s.agentLogs }

// SetMCP wires the relay MCP gateway (design v5). Nil leaves the /mcp routes
// answering 503; /admin/mcp routes still require an admin session.
func (s *Server) SetMCP(m *mcpgateway.Server) {
	s.mcp = m
	if m != nil {
		m.SetClientIP(s.clientIP)
	}
}

func (s *Server) SetAdminHash(hash []byte) { s.adminHash = hash }

// Handler builds the mux.
func (s *Server) Handler(web http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /clients/relay-poll.sh", s.handlePollScript)
	mux.HandleFunc("GET /clients/relay-tail.sh", s.handleTailScript)
	mux.HandleFunc("GET /clients/relay-watch.sh", s.handleWatchScript)
	mux.HandleFunc("GET /clients/relay-watch-hermes.sh", s.handleWatchHermesScript)
	mux.HandleFunc("GET /clients/relay-tail-supervisor.py", s.handleTailSupervisorScript)
	// Go receiver prototype (DESIGN §8.9): redirect to the Release asset.
	mux.HandleFunc("GET /clients/relay-tail", s.handleTailBinary)
	mux.HandleFunc("POST /register", s.handleRegister)
	mux.HandleFunc("POST /messages", s.handleSend)
	mux.HandleFunc("GET /messages", s.handlePull)
	// The room read-back (§7.8): the pull above is a delivery queue and drops
	// what the peer already acked, so a member that wants to see what the others
	// just said before it answers needs this read-only view.
	mux.HandleFunc("GET /messages/room", s.handleRoomHistory)
	// SSE push (DESIGN §4.4b): same delivery view as /messages, held open.
	// Outbound-only — works behind caddy/tailnet, no inbound to assistants.
	mux.HandleFunc("GET /messages/stream", s.handleStream)
	mux.HandleFunc("POST /ack", s.handleAck)
	mux.HandleFunc("POST /heartbeat", s.handleHeartbeat)
	mux.HandleFunc("POST /logs", s.handleAgentLogs)
	mux.HandleFunc("GET /peers", s.handlePeers)
	mux.HandleFunc("GET /tickets", s.handleMyTickets)
	mux.HandleFunc("GET /tickets/{id}", s.handleMyTicket)
	mux.HandleFunc("POST /tickets/{id}/subscriptions", s.handleMyTicketSubscription)
	// Orchestration commands (ADR-0009): claim/renew/abandon a generation and
	// add DAG edges. All are additive to the legacy ticket read routes.
	mux.HandleFunc("POST /tickets/{id}/claim", s.handleMyTicketClaim)
	mux.HandleFunc("POST /tickets/{id}/renew", s.handleMyTicketRenew)
	mux.HandleFunc("POST /tickets/{id}/abandon", s.handleMyTicketAbandon)
	mux.HandleFunc("POST /tickets/{id}/deps", s.handleMyTicketDeps)
	mux.HandleFunc("POST /tickets/{id}/decision-gate", s.handleMyTicketDecisionGate)
	mux.HandleFunc("POST /runs", s.handleCreateRun)
	mux.HandleFunc("GET /runs", s.handleListRuns)
	mux.HandleFunc("GET /runs/{id}", s.handleGetRun)
	mux.HandleFunc("POST /runs/{id}/cancel", s.handleCancelRun)
	mux.HandleFunc("POST /verify/smoke", s.handleSmoke)
	// Prompt distribution (§8.6): peers pull worker-instruction updates
	// here when heartbeat signals prompt_update. Authed, per-identity.
	mux.HandleFunc("GET /prompts/current", s.handlePromptCurrent)
	// Resource hub (DESIGN §4.12): grant-scoped, read-only. ADR 0004 (manifest)
	// and ADR 0005 (fetch); secret responses are no-store and audited.
	mux.HandleFunc("GET /resources/current", s.handleResourcesCurrent)
	mux.HandleFunc("GET /resources/secrets/{name}", s.handleResourceSecret)
	mux.HandleFunc("GET /resources/mcp/{name}", s.handleResourceMCP)
	mux.HandleFunc("GET /resources/skills/{name}", s.handleResourceSkill)
	// Self-service registration (ADR 0006): staged submissions, never direct
	// writes to the live hub.
	mux.HandleFunc("POST /resources/submissions", s.handleResourceSubmit)
	mux.HandleFunc("POST /resources/submissions/skill", s.handleResourceSubmitSkill)
	mux.HandleFunc("GET /resources/submissions/mine", s.handleResourceSubmissionsMine)
	mux.HandleFunc("DELETE /resources/submissions/{id}", s.handleResourceSubmissionWithdraw)
	mux.HandleFunc("POST /resources/takedowns", s.handleResourceTakedownRequest)
	mux.HandleFunc("GET /resources/takedowns/mine", s.handleResourceTakedownsMine)

	mux.HandleFunc("POST /admin/login", s.handleAdminLogin)
	mux.HandleFunc("POST /admin/logout", s.handleAdminLogout)
	mux.HandleFunc("POST /admin/invites", s.requireAdmin(s.handleAdminCreateInvite))
	mux.HandleFunc("GET /admin/invites", s.requireAdmin(s.handleAdminListInvites))
	mux.HandleFunc("DELETE /admin/invites/{code}", s.requireAdmin(s.handleAdminDeleteInvite))
	mux.HandleFunc("GET /admin/peers", s.requireAdmin(s.handleAdminListPeers))
	mux.HandleFunc("PATCH /admin/peers/{id}", s.requireAdmin(s.handleAdminPatchPeer))
	mux.HandleFunc("DELETE /admin/peers/{id}", s.requireAdmin(s.handleAdminDeletePeer))
	mux.HandleFunc("GET /admin/tokens", s.requireAdmin(s.handleAdminListTokens))
	mux.HandleFunc("DELETE /admin/tokens/{id}", s.requireAdmin(s.handleAdminRevokeToken))
	mux.HandleFunc("POST /admin/tokens/rotate", s.requireAdmin(s.handleAdminRotateToken))
	mux.HandleFunc("GET /admin/messages", s.requireAdmin(s.handleAdminMessages))
	mux.HandleFunc("GET /admin/messages/export", s.requireAdmin(s.handleAdminExport))
	mux.HandleFunc("POST /admin/messages/approve", s.requireAdmin(s.handleAdminApprove))
	mux.HandleFunc("POST /admin/fuse/reset", s.requireAdmin(s.handleAdminFuseReset))
	mux.HandleFunc("GET /admin/audit", s.requireAdmin(s.handleAdminAudit))
	mux.HandleFunc("GET /admin/logs", s.requireAdmin(s.handleAdminLogs))
	mux.HandleFunc("GET /admin/logs/export", s.requireAdmin(s.handleAdminLogsExport))
	mux.HandleFunc("POST /admin/prompts", s.requireAdmin(s.handleAdminPrompts))
	mux.HandleFunc("GET /admin/prompts/versions", s.requireAdmin(s.handleAdminPromptVersions))
	mux.HandleFunc("GET /admin/prompts/diff", s.requireAdmin(s.handleAdminPromptDiff))
	mux.HandleFunc("GET /admin/stats", s.requireAdmin(s.handleAdminStats))
	mux.HandleFunc("GET /admin/config", s.requireAdmin(s.handleAdminConfig))
	mux.HandleFunc("GET /admin/health", s.requireAdmin(s.handleAdminHealth))
	// Live operator event feed (ADR-0008): console-only SSE, separate hub.
	mux.HandleFunc("GET /admin/events/stream", s.requireAdmin(s.handleAdminEventsStream))
	mux.HandleFunc("GET /admin/tickets", s.requireAdmin(s.handleAdminTickets))
	mux.HandleFunc("GET /admin/attention", s.requireAdmin(s.handleAdminAttention))
	mux.HandleFunc("POST /admin/tickets/{id}/reassign", s.requireAdmin(s.handleAdminReassign))
	mux.HandleFunc("POST /admin/tickets/{id}/abandon", s.requireAdmin(s.handleAdminTicketAbandon))
	mux.HandleFunc("POST /admin/tickets/{id}/reopen", s.requireAdmin(s.handleAdminTicketReopen))
	mux.HandleFunc("POST /admin/tickets/{id}/deps", s.requireAdmin(s.handleAdminTicketDeps))
	mux.HandleFunc("POST /admin/tickets/{id}/decision-gate", s.requireAdmin(s.handleAdminTicketDecisionGate))
	mux.HandleFunc("POST /admin/runs", s.requireAdmin(s.handleAdminCreateRun))
	mux.HandleFunc("GET /admin/runs", s.requireAdmin(s.handleAdminListRuns))
	mux.HandleFunc("GET /admin/runs/{id}", s.requireAdmin(s.handleAdminGetRun))
	mux.HandleFunc("POST /admin/runs/{id}/cancel", s.requireAdmin(s.handleAdminCancelRun))

	// Muse account authorization + keepalive (§4.9). Optional: all handlers
	// answer 503 when no service is wired, so the routes stay discoverable.
	mux.HandleFunc("GET /admin/resources", s.requireAdmin(s.handleAdminResourcesList))
	mux.HandleFunc("GET /admin/resources/{kind}/{name}", s.requireAdmin(s.handleAdminResourceGet))
	mux.HandleFunc("PUT /admin/resources/{kind}/{name}", s.requireAdmin(s.handleAdminResourcePut))
	mux.HandleFunc("POST /admin/resources/skill", s.requireAdmin(s.handleAdminResourceSkillUpload))
	mux.HandleFunc("DELETE /admin/resources/{kind}/{name}", s.requireAdmin(s.handleAdminResourceDelete))
	mux.HandleFunc("POST /admin/resources/{kind}/{name}/grants", s.requireAdmin(s.handleAdminResourceGrant))
	mux.HandleFunc("DELETE /admin/resources/{kind}/{name}/grants/{peer}", s.requireAdmin(s.handleAdminResourceRevoke))
	mux.HandleFunc("GET /admin/resources/skill/{name}/archive", s.requireAdmin(s.handleAdminResourceSkillArchive))
	mux.HandleFunc("GET /admin/resource-submissions", s.requireAdmin(s.handleAdminResourceSubmissions))
	mux.HandleFunc("GET /admin/resource-submissions/{id}", s.requireAdmin(s.handleAdminResourceSubmissionGet))
	mux.HandleFunc("GET /admin/resource-submissions/{id}/archive", s.requireAdmin(s.handleAdminResourceSubmissionArchive))
	mux.HandleFunc("POST /admin/resource-submissions/{id}/approve", s.requireAdmin(s.handleAdminResourceSubmissionApprove))
	mux.HandleFunc("POST /admin/resource-submissions/{id}/reject", s.requireAdmin(s.handleAdminResourceSubmissionReject))
	mux.HandleFunc("POST /admin/resource-submissions/bulk", s.requireAdmin(s.handleAdminResourceSubmissionsBulk))
	mux.HandleFunc("GET /admin/resource-takedowns", s.requireAdmin(s.handleAdminResourceTakedowns))
	mux.HandleFunc("POST /admin/resource-takedowns/{id}/approve", s.requireAdmin(s.handleAdminResourceTakedownApprove))
	mux.HandleFunc("POST /admin/resource-takedowns/{id}/reject", s.requireAdmin(s.handleAdminResourceTakedownReject))
	mux.HandleFunc("GET /admin/muse/accounts", s.requireAdmin(s.handleAdminMuseList))
	mux.HandleFunc("POST /admin/muse/accounts", s.requireAdmin(s.handleAdminMuseCreate))
	mux.HandleFunc("PATCH /admin/muse/accounts/{id}", s.requireAdmin(s.handleAdminMusePatch))
	mux.HandleFunc("DELETE /admin/muse/accounts/{id}", s.requireAdmin(s.handleAdminMuseDelete))
	mux.HandleFunc("POST /admin/muse/accounts/{id}/keepalive", s.requireAdmin(s.handleAdminMuseKeepalive))
	mux.HandleFunc("POST /admin/muse/accounts/{id}/wake", s.requireAdmin(s.handleAdminMuseWake))
	mux.HandleFunc("POST /admin/muse/keepalive", s.requireAdmin(s.handleAdminMuseKeepaliveAll))
	mux.HandleFunc("GET /admin/muse/status", s.requireAdmin(s.handleAdminMuseStatus))
	mux.HandleFunc("POST /admin/muse/chat", s.requireAdmin(s.handleAdminMuseChatStart))
	mux.HandleFunc("GET /admin/muse/chat/status", s.requireAdmin(s.handleAdminMuseChatStatus))
	mux.HandleFunc("POST /admin/muse/chat/settings", s.requireAdmin(s.handleAdminMuseChatSettings))
	mux.HandleFunc("GET /admin/muse/chat/{id}", s.requireAdmin(s.handleAdminMuseChatGet))
	mux.HandleFunc("POST /admin/muse/chat/{id}/cancel", s.requireAdmin(s.handleAdminMuseChatCancel))
	mux.HandleFunc("POST /admin/muse/chat/{id}/approvals/{approval_id}/decide", s.requireAdmin(s.handleAdminMuseChatApprovalDecide))
	mux.HandleFunc("POST /admin/muse/accounts/{id}/chat-access", s.requireAdmin(s.handleAdminMuseChatAccess))
	mux.HandleFunc("POST /admin/muse/accounts/{id}/approval-access", s.requireAdmin(s.handleAdminMuseApprovalAccess))
	mux.HandleFunc("GET /admin/muse/chat/thread", s.requireAdmin(s.handleAdminMuseChatThread))
	// Read-only P0/P1 diagnostic probe (POST only because the probe carries a
	// JSON body; it issues GET /approvals upstream and decides nothing).
	mux.HandleFunc("POST /admin/muse/chat/probe/approvals", s.requireAdmin(s.handleAdminMuseChatProbeApprovals))
	// The old mutating POST /admin/muse/chat/probe/decide route was removed:
	// it bypassed the approval switch, association, deciding audit and
	// single-flight lock. All decisions now go through the guarded card route
	// POST /admin/muse/chat/{id}/approvals/{approval_id}/decide.

	// Console command center (§9.5): operator sends, rooms, inbox. The
	// operator speaks on the normal message path as the reserved "operator"
	// identity, so there are no new agent-facing endpoints (§2.1).
	mux.HandleFunc("POST /admin/messages", s.requireAdmin(s.handleAdminSend))
	mux.HandleFunc("GET /admin/rooms", s.requireAdmin(s.handleAdminListRooms))
	mux.HandleFunc("POST /admin/rooms", s.requireAdmin(s.handleAdminCreateRoom))
	mux.HandleFunc("PATCH /admin/rooms/{id}", s.requireAdmin(s.handleAdminPatchRoom))
	mux.HandleFunc("POST /admin/rooms/{id}/dissolve", s.requireAdmin(s.handleAdminDissolveRoom))
	mux.HandleFunc("POST /admin/rooms/{id}/members", s.requireAdmin(s.handleAdminAddRoomMember))
	mux.HandleFunc("DELETE /admin/rooms/{id}/members/{peer}", s.requireAdmin(s.handleAdminRemoveRoomMember))
	mux.HandleFunc("GET /admin/inbox", s.requireAdmin(s.handleAdminInbox))
	mux.HandleFunc("POST /admin/inbox/read", s.requireAdmin(s.handleAdminInboxRead))

	// Console command center redirect (§9.5): points into the SPA console route /#command.
	mux.HandleFunc("GET /admin/command", s.requireAdmin(s.handleCommandPage))

	// Web self-update (DESIGN §10.4): releases-only, verified, systemd-only.
	mux.HandleFunc("GET /admin/update/status", s.requireAdmin(s.handleAdminUpdateStatus))
	mux.HandleFunc("POST /admin/update/check", s.requireAdmin(s.handleAdminUpdateCheck))
	mux.HandleFunc("POST /admin/update/apply", s.requireAdmin(s.handleAdminUpdateApply))

	// Relay MCP gateway v5: one handler family for /mcp, /mcp/<service>, and
	// the public /mcp/health. Admin routes are wrapped in the same session
	// auth as every other /admin API.
	mux.Handle("/mcp", http.HandlerFunc(s.handleMCP))
	mux.Handle("/mcp/", http.HandlerFunc(s.handleMCP))
	mux.Handle("/admin/mcp", s.requireAdminHandler(http.HandlerFunc(s.handleMCPAdmin)))
	mux.Handle("/admin/mcp/", s.requireAdminHandler(http.HandlerFunc(s.handleMCPAdmin)))

	if web != nil {
		// Catch-all for the embedded console (longest-match wins over "/";
		// API routes above take precedence).
		mux.Handle("/", web)
	}
	return s.metricsMiddleware(s.idempotencyMiddleware(mux))
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	// 4xx responses use the structured receipt envelope; 5xx keeps the old
	// compact shape (internal failures are not actionable client errors).
	if code >= 400 && code < 500 {
		writeReceipt(w, code, defaultReceiptCode(code), msg, nil)
		return
	}
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}

func (s *Server) readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, int64(s.cfg.MaxBodyBytes))
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, 400, "bad json body")
		return false
	}
	return true
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
}

// clientIP resolves the peer IP. X-Forwarded-For is trusted only when the
// TCP peer is inside the configured trusted-proxy CIDR (default loopback);
// otherwise any client could spoof audit/last_ip via a forged header.
func (s *Server) clientIP(r *http.Request) string {
	remote := r.RemoteAddr
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	if h := r.Header.Get("X-Forwarded-For"); h != "" {
		if ip := net.ParseIP(host); ip != nil && s.cfg.TrustedProxyNet().Contains(ip) {
			parts := strings.Split(h, ",")
			if first := strings.TrimSpace(parts[0]); first != "" {
				return first
			}
		}
	}
	return host
}

// authed resolves the bearer token. Writes 401 on failure.
//
// The whole authentication phase runs inside the pre-auth admission gate: a
// token flood is bounded per IP, and only a *failed* lookup is recorded in
// the failure window. A successful request never counts.
func (s *Server) authed(w http.ResponseWriter, r *http.Request) (*store.Peer, *store.TokenRow) {
	ip, release, ok := s.preAuthAdmit(w, r)
	if !ok {
		return nil, nil
	}
	defer release()
	tok := bearer(r)
	p, t, err := s.auth.Authenticate(tok)
	if err != nil {
		log.Printf("auth error: %v", err)
		writeErr(w, 500, "auth failure")
		return nil, nil
	}
	if p == nil {
		s.preAuth.recordFail(ip)
		s.writeReceipt(w, 401, "unauthorized", "unauthorized", nil)
		return nil, nil
	}
	s.auth.Touch(t.ID, s.clientIP(r))
	return p, t
}

// checkVersion enforces §8.5: below min_client → 426.
func (s *Server) checkVersion(w http.ResponseWriter, p *store.Peer) bool {
	if p.ProtocolVer < s.cfg.MinClient {
		s.writeReceipt(w, 426, "protocol_outdated",
			"upgrade required: re-run the current onboarding prompt", nil)
		return false
	}
	return true
}

// ---- protocol handlers (Appendix A) ----

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"ok": true, "version": 2,
		"protocol": s.cfg.Protocol, "min_client": s.cfg.MinClient,
	}
	if rev := ReceiverRev(); rev != "" {
		out["receiver_rev"] = rev
	}
	// Current embedded watch-layer artifact (§8.9b). The console reads the
	// same value from /admin/stats; peers compare it with their own report.
	if v := web.WatchScriptVersion(); v != "" {
		out["script_kind"] = web.MuseWatchKind
		out["script_version"] = v
		// Public artifact digest: lets a human verify a manually downloaded
		// /clients/relay-watch.sh without auth (same value as script_update).
		out["script_sha256"] = web.WatchScriptSHA256()
	}
	writeJSON(w, 200, out)
}

// handlePollScript serves the versioned polling script (no auth: static
// content). Assistants download it during onboarding — never hand-write
// protocol details.
func (s *Server) handlePollScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(web.PollScript()))
}

// handleTailScript serves the SSE tail daemon (no auth: static content).
// Assistants download it when choosing push over polling — never hand-write
// protocol details.
func (s *Server) handleTailScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(web.TailScript()))
}

// handleWatchScript serves the Muse thin-shell layer (no auth: static
// content). Assistants download it during Go-first onboarding instead of
// hunting the repo — never hand-write wake/dedup details.
func (s *Server) handleWatchScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(web.WatchScript()))
}

// handleWatchHermesScript serves the Hermes thin-shell layer (no auth:
// static content). Same shape as the Muse layer — watchdog, spool drain,
// event dedup — with a hermes-specific wake(): one-shot `hermes chat -q`
// worker under a single-flight lock. Served so a resident Hermes during
// onboarding never hand-writes the wake/lock details (clients/hermes/).
func (s *Server) handleWatchHermesScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(web.WatchHermesScript()))
}

// handleTailSupervisorScript serves the resident Hermes wake layer (no auth:
// static content). Hermes-only by design — the other assistant types wake
// through their own runtime hooks, and their onboarding prompts never point at
// this URL (prompts_test enforces that). Onboarding downloads it instead of
// hand-writing wake/lock/backoff details (clients/hermes/).
func (s *Server) handleTailSupervisorScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(web.TailSupervisorScript()))
}

// handleTailBinary redirects to the Go receiver prototype for the requested
// arch (DESIGN §8.9). Binaries ride the GitHub Release (same source as the
// Web updater), not the embed — the server never proxies multi-MB blobs.
// Usage: GET /clients/relay-tail?arch=amd64 (default amd64).
func (s *Server) handleTailBinary(w http.ResponseWriter, r *http.Request) {
	arch := r.URL.Query().Get("arch")
	if arch == "" {
		arch = "amd64"
	}
	if arch != "amd64" && arch != "arm64" {
		writeErr(w, 400, "arch must be amd64 or arm64")
		return
	}
	tag := web.BinaryVersion()
	if tag == "" || tag == "dev" {
		writeErr(w, 404, "binary releases start after this build; use the shell scripts")
		return
	}
	target := "https://github.com/AlixWang/agent-relay/releases/download/" + tag +
		"/relay-tail-linux-" + arch
	http.Redirect(w, r, target, http.StatusFound)
}

type registerReq struct {
	Code            string `json:"code"`
	ID              string `json:"id"`
	AgentType       string `json:"agent_type"`
	ProtocolVersion int    `json:"protocol_version"`
	// Capabilities accepts either a JSON string ('{"shell":true}') or an
	// object ({"shell":true}). Humans hand-write curl; objects are the
	// natural shape and must not 400 (hermes heartbeat bug).
	Capabilities json.RawMessage `json:"capabilities"`
	// Profile is the assistant's self-intro (§8.7): capabilities + usual
	// tasks in one or two sentences, for routing unassigned work.
	Profile string `json:"profile"`
}

// capsOrDefault normalizes the dual-shape capabilities field for
// register/heartbeat. Unparseable input falls back to "{}" instead of
// 400: capabilities are advisory metadata, never worth rejecting a peer.
// (The strict-decode 400 on object-shaped capabilities was the hermes
// heartbeat bug: humans naturally write {"shell":true}, not a string.)
func capsOrDefault(raw json.RawMessage) string {
	s, err := capsString(raw)
	if err != nil {
		return "{}"
	}
	return s
}

// capsString normalizes the dual-shape capabilities field to a JSON
// object string for storage. Empty/missing → "{}". Invalid → error.
func capsString(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "{}", nil
	}
	// Quoted string: unquote, must itself be valid JSON (object preferred
	// but any valid JSON is stored verbatim — List re-parses leniently).
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", err
		}
		if s == "" {
			return "{}", nil
		}
		if !json.Valid([]byte(s)) {
			return "", fmt.Errorf("capabilities string is not JSON")
		}
		return s, nil
	}
	if !json.Valid(raw) {
		return "", fmt.Errorf("capabilities is not JSON")
	}
	return string(raw), nil
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	ip, release, ok := s.preAuthAdmit(w, r)
	if !ok {
		return
	}
	defer release()
	var req registerReq
	if !s.readJSON(w, r, &req) {
		return
	}
	// Stale onboarding prompts are rejected at the door (§8.5): minting a
	// token for a client that can never pass the 426 gate would only
	// produce a confusing register-ok-then-everything-426 experience.
	if req.ProtocolVersion < s.cfg.MinClient {
		s.writeReceipt(w, 426, "protocol_outdated",
			"upgrade required: re-run the current onboarding prompt", nil)
		return
	}
	peer, plaintext, err := s.auth.Register(req.Code, req.ID, req.AgentType,
		req.ProtocolVersion, capsOrDefault(req.Capabilities), time.Now().Unix())
	if err != nil {
		s.preAuth.recordFail(ip)
		if re, ok := err.(*auth.RegisterError); ok {
			writeErr(w, 400, re.Code+": "+re.Detail)
			return
		}
		log.Printf("register error: %v", err)
		writeErr(w, 500, "register failed")
		return
	}
	// Profile at register (§8.7): seed the intro immediately so routing
	// works before the first heartbeat.
	now := time.Now().Unix()
	if req.Profile != "" {
		_ = s.st.UpdatePeerProfile(peer.ID, req.Profile, now)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "peer_id": peer.ID, "token": plaintext})
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	var req queue.SendRequest
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.From == "" {
		req.From = peer.ID
	}
	if req.From != peer.ID {
		writeErr(w, 403, "from must match your authenticated identity")
		return
	}
	now := time.Now().Unix()
	res, err := s.queue.SendWithMeta(&req, now)
	if err != nil {
		s.sendRejection(w, err)
		return
	}
	seq, held, rootID := res.Seq, res.Held, res.RootID
	if held {
		writeJSON(w, 202, map[string]any{"ok": true, "held": true, "seq": seq, "id": req.ID, "thread": rootID})
		return
	}
	// A newly visible message wakes only its targets (ADR-0008). Held (202)
	// messages are invisible until admin approve wakes them. The projector is
	// poked immediately so the work item appears without waiting for its tick.
	if res.DeliveryGate != "deps_waiting" {
		s.notifyMessageTargets(req.To, rootID, req.From)
	}
	s.notifyWork()
	s.notifyAdminEvent("message.created", map[string]any{
		"seq": seq, "id": req.ID, "from": req.From, "to": req.To,
		"kind": req.Kind, "thread": rootID,
	})
	if res.DeliveryGate != "deps_waiting" && (req.Kind == "" || req.Kind == "task") {
		if s.muse != nil && req.To != "*" && req.To != "@pool" && req.To != auth.OperatorID && req.To != auth.SystemID && !strings.HasPrefix(req.To, "grp_") {
			s.muse.MaybeWakeForTask(req.To)
		}
	}
	// Opportunistic verify completion: a result/ack may complete smoke.
	if done, _ := s.verify.CheckCompletion(peer.ID, now); done {
		log.Printf("peer verified: %s", peer.ID)
	}
	out := map[string]any{"ok": true, "seq": seq, "id": req.ID}
	if res.DeliveryGate != "" {
		out["delivery_gate"] = res.DeliveryGate
	}
	writeJSON(w, 200, out)
}

func (s *Server) sendRejection(w http.ResponseWriter, err error) {
	if rej, ok := err.(*guard.Rejection); ok {
		status := 400
		switch rej.Code {
		case "rate_limited":
			retry := rej.Retry
			if retry < 1 {
				retry = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			if rej.Data == nil {
				rej.Data = map[string]any{"retry_after_secs": retry}
			}
			status = 429
		case "permission_not_authorized":
			status = 403
		case "duplicate_id", "loop_fuse_tripped", "loop_guard",
			"permission_already_decided", "permission_expired",
			"bad_permission_ref", "permission_rate_limited", "progress_throttled",
			"status_throttled", "status_already_terminal", "ambiguous_recipient",
			"assignment_fenced", "circuit_broken", "delegation_depth_exceeded",
			"cyclic_dependency", "dependency_failed", "run_not_active",
			"dag_limit_exceeded", "waiting_deps", "not_claimable",
			"decision_gate_pending", "decision_gate_conflict":
			status = 409
		}
		s.writeReceipt(w, status, rej.Code, rej.Error(), rej.Data)
		return
	}
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "duplicate_id"),
		strings.HasPrefix(msg, "loop_fuse_tripped"),
		strings.HasPrefix(msg, "loop_guard"),
		strings.HasPrefix(msg, "permission_already_decided"),
		strings.HasPrefix(msg, "permission_expired"),
		strings.HasPrefix(msg, "bad_permission_ref"),
		strings.HasPrefix(msg, "permission_rate_limited"),
		strings.HasPrefix(msg, "progress_throttled"),
		strings.HasPrefix(msg, "status_throttled"),
		strings.HasPrefix(msg, "status_already_terminal"),
		strings.HasPrefix(msg, "ambiguous_recipient"),
		strings.HasPrefix(msg, "assignment_fenced"),
		strings.HasPrefix(msg, "circuit_broken"),
		strings.HasPrefix(msg, "delegation_depth_exceeded"),
		strings.HasPrefix(msg, "cyclic_dependency"),
		strings.HasPrefix(msg, "dependency_failed"),
		strings.HasPrefix(msg, "run_not_active"),
		strings.HasPrefix(msg, "dag_limit_exceeded"),
		strings.HasPrefix(msg, "waiting_deps"),
		strings.HasPrefix(msg, "not_claimable"):
		code := strings.SplitN(msg, ":", 2)[0]
		s.writeReceipt(w, 409, code, msg, nil)
	case strings.HasPrefix(msg, "rate_limited"):
		w.Header().Set("Retry-After", "10")
		s.writeReceipt(w, 429, "rate_limited", msg, map[string]any{"retry_after_secs": 10})
	default:
		if strings.HasPrefix(msg, "bad_message") {
			s.writeReceipt(w, 400, "bad_message", msg, nil)
			return
		}
		log.Printf("send error: %v", err)
		writeErr(w, 500, "send failed")
	}
}

func (s *Server) handlePull(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	forID := r.URL.Query().Get("for")
	if forID == "" {
		forID = peer.ID
	}
	if forID != peer.ID {
		writeErr(w, 403, "for must match your authenticated identity")
		return
	}
	// Two delivery modes on one endpoint. `since` present is the legacy
	// cursor protocol (kept so an un-upgraded receiver still works against a
	// new gateway); absent means "server, tell me what is due" — one message
	// per scope, FIFO enforced by the query (§5.4).
	rawSince := r.URL.Query().Get("since")
	since, _ := strconv.ParseInt(rawSince, 10, 64)
	var msgs []*store.Message
	var err error
	if rawSince == "" {
		msgs, err = s.queue.ScopeHead(forID, 200)
	} else {
		msgs, err = s.queue.Visible(forID, since, 200)
	}
	if err != nil {
		log.Printf("pull error: %v", err)
		writeErr(w, 500, "pull failed")
		return
	}
	next := since
	items := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		if m.Seq > next {
			next = m.Seq
		}
		items = append(items, map[string]any{
			"seq": m.Seq, "id": m.ID, "from": m.Sender, "to": m.Recipient,
			"kind": m.Kind, "in_reply_to": m.InReplyTo, "thread": m.RootID,
			"payload": m.Payload, "created_at": m.CreatedAt,
			"approval_state": m.ApprovalState,
			"status":         m.Status, "op": m.Op, "target": m.Target,
			"detail": m.Detail, "decision": m.Decision, "expires_at": m.ExpiresAt,
		})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "items": items, "next_since": next})
}

// handleRoomHistory serves GET /messages/room?room=grp_x&limit=n: the newest
// messages of a room the caller belongs to, oldest-first, regardless of ack
// state. Members use it to look at what the others just said before they answer
// (§7.8) — the pull endpoint cannot serve that, because it drops everything the
// peer already acked. Private replies that share the thread stay hidden from
// everyone but their addressee (the store applies the delivery rule).
func (s *Server) handleRoomHistory(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	room := strings.TrimSpace(r.URL.Query().Get("room"))
	if room == "" {
		writeErr(w, 400, "room required")
		return
	}
	if !strings.HasPrefix(room, "grp_") {
		writeErr(w, 400, "room must be grp_<slug>")
		return
	}
	if existing, _ := s.st.GetRoom(room); existing == nil {
		writeErr(w, 404, "unknown room")
		return
	}
	if member, _ := s.st.IsRoomMember(room, peer.ID); !member {
		writeErr(w, 403, "not a member of "+room)
		return
	}
	limit := 20
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = v
	}
	includeStatus := r.URL.Query().Get("include_status") == "1"
	msgs, err := s.st.LastNVisibleInThreadFiltered(room, peer.ID, limit, includeStatus)
	if err != nil {
		log.Printf("room history error: %v", err)
		writeErr(w, 500, "room history failed")
		return
	}
	items := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		items = append(items, map[string]any{
			"seq": m.Seq, "id": m.ID, "from": m.Sender, "to": m.Recipient,
			"kind": m.Kind, "in_reply_to": m.InReplyTo, "thread": m.RootID,
			"payload": m.Payload, "created_at": m.CreatedAt,
			"status": m.Status, "op": m.Op, "target": m.Target,
			"detail": m.Detail, "decision": m.Decision, "expires_at": m.ExpiresAt,
		})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "room": room, "items": items})
}

type ackReq struct {
	MessageID string `json:"message_id"`
	// IDs acks a batch in one call, with the same visibility rules as
	// message_id (a group wake can carry a dozen chat messages; N curls is N
	// chances to drop one). Ids that cannot take an ack are reported back in
	// "skipped" instead of failing the whole call.
	IDs []string `json:"ids"`
	By  string   `json:"by"`
}

// maxAckBatch bounds one /ack call: a wake batch is tens of messages, and an
// unbounded loop is a free way to pin the store.
const maxAckBatch = 200

func (s *Server) handleAck(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	var req ackReq
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.By == "" {
		req.By = peer.ID
	}
	if req.By != peer.ID {
		writeErr(w, 403, "by must match your authenticated identity")
		return
	}
	ids := req.IDs
	if req.MessageID != "" {
		ids = append([]string{req.MessageID}, ids...)
	}
	if len(ids) == 0 {
		writeErr(w, 400, "message_id or ids required")
		return
	}
	if len(ids) > maxAckBatch {
		writeErr(w, 400, fmt.Sprintf("at most %d ids per call", maxAckBatch))
		return
	}
	now := time.Now().Unix()
	acked := 0
	var skipped []string
	for _, id := range ids {
		ok, err := s.queue.AckByID(id, req.By, now)
		if err != nil {
			log.Printf("ack error: %v", err)
			writeErr(w, 500, "ack failed")
			return
		}
		if ok {
			acked++
		} else {
			skipped = append(skipped, id)
		}
	}
	if acked > 0 {
		// Advancing the read watermark makes the next message in the scope
		// deliverable: wake this peer so mode=scope_head pushes it now
		// instead of on the next unrelated wake-up.
		s.notifyPeers(peer.ID)
		s.notifyAdminEvent("message.acked", map[string]any{
			"by": req.By, "acked": acked, "ids": ids,
		})
	}
	if done, _ := s.verify.CheckCompletion(peer.ID, now); done {
		log.Printf("peer verified: %s", peer.ID)
	}
	out := map[string]any{"ok": true, "acked": acked}
	if len(skipped) > 0 {
		// Not an error: unknown id, held for approval, or already acked —
		// the caller re-acking a batch after a crash must stay a no-op.
		out["skipped"] = skipped
	}
	writeJSON(w, 200, out)
}

type heartbeatReq struct {
	ID              string `json:"id"`
	ProtocolVersion int    `json:"protocol_version"`
	// Capabilities accepts a JSON string or object (same dual shape as
	// register). Missing/empty keeps the stored value.
	Capabilities json.RawMessage `json:"capabilities"`
	// PromptVersion is the peer's confirmed worker-instruction revision
	// (§8.6). The response carries prompt_update=true when the server
	// runs a newer revision and the peer should pull /prompts/current.
	PromptVersion int `json:"prompt_version"`
	// Profile is the peer's self-reported intro (§8.7): capabilities +
	// usual tasks, distilled from its own memory. Empty keeps the stored
	// value; the server nudges a refresh when it goes stale.
	Profile string `json:"profile"`
	// ClientVersion is the receiver client build tag (§8.9), e.g. the
	// relay-tail binary release. Empty = not reporting (shell scripts
	// have no version).
	ClientVersion string `json:"client_version"`
	// ClientRev is the receiver source revision (§8.9) baked at build time
	// (-X main.receiverRev). This — not the release tag — is what the
	// update nudge compares: a release that only touches the server, docs
	// or prompt templates leaves it unchanged, so nobody gets nagged.
	ClientRev string `json:"client_rev"`
	// ScriptKind/ScriptVersion are the watch-layer script self-report
	// (§8.9b): e.g. muse-watch / 1.0.1. Empty version = not reporting (an
	// old script) and the server never nudges it. The value is stored on the
	// peer and compared exactly with the version parsed from the embedded
	// artifact; a mismatch yields a `script_update` event in the response.
	ScriptKind    string `json:"script_kind"`
	ScriptVersion string `json:"script_version"`
	// MemoryReconciled is the assistant's one-line summary of the relay
	// rules it purged or rewrote in its own memory while applying a
	// prompt_update (§8.6). MemoryVersion is the revision it reconciled
	// against; 0 falls back to prompt_version, then the server's current.
	MemoryReconciled string `json:"memory_reconciled"`
	MemoryVersion    int    `json:"memory_version"`
	// ResourcesRev is the resource-hub manifest digest the assistant last
	// applied (ADR 0004); "none" after syncing an empty manifest, "" = not
	// reporting (never clobbers).
	ResourcesRev string `json:"resources_rev"`
}

const maxMemoryNoteRunes = 500

// parseSemver parses the release-shaped versions used by watch scripts:
// optional "v", three numeric components, optional -prerelease/+build suffix.
// It deliberately accepts only the shape WATCH_VERSION has used so a garbage
// report falls back to the legacy exact-equality behavior instead of being
// silently ignored.
func parseSemver(s string) ([3]int, bool) {
	var out [3]int
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		if p == "" {
			return out, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// semverLess reports whether a < b, and whether both parsed. Callers use the
// second result to keep the exact-equality trigger when a version is not
// semver-shaped (e.g. a hand-edited local version).
func semverLess(a, b string) (less bool, ok bool) {
	av, aok := parseSemver(a)
	bv, bok := parseSemver(b)
	if !aok || !bok {
		return false, false
	}
	for i := range av {
		if av[i] != bv[i] {
			return av[i] < bv[i], true
		}
	}
	return false, true
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	var req heartbeatReq
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.ID == "" {
		req.ID = peer.ID
	}
	if req.ID != peer.ID {
		writeErr(w, 403, "id must match your authenticated identity")
		return
	}
	pv := req.ProtocolVersion
	if pv == 0 {
		pv = peer.ProtocolVer
	}
	caps := capsOrDefault(req.Capabilities)
	if caps == "{}" {
		caps = peer.Capabilities
	}
	now := time.Now().Unix()
	if err := s.presence.Beat(peer.ID, pv, caps, req.PromptVersion, req.Profile, req.ClientVersion, req.ScriptKind, req.ScriptVersion, now); err != nil {
		writeErr(w, 500, "heartbeat failed")
		return
	}
	_ = s.presence.BeatClientRev(peer.ID, req.ClientRev, now)
	if rr := strings.TrimSpace(req.ResourcesRev); rr != "" && len(rr) <= 80 {
		_ = s.st.UpdatePeerResourcesRev(peer.ID, rr, now)
	}
	if note := strings.TrimSpace(req.MemoryReconciled); note != "" {
		if r := []rune(note); len(r) > maxMemoryNoteRunes {
			note = string(r[:maxMemoryNoteRunes])
		}
		mv := req.MemoryVersion
		if mv <= 0 {
			mv = req.PromptVersion
		}
		if mv <= 0 {
			mv = prompts.PromptVersion
		}
		if err := s.presence.BeatMemory(peer.ID, note, mv, now); err == nil {
			_ = s.st.AppendAudit(peer.ID, "peer.memory_reconciled",
				fmt.Sprintf("version=%d note=%s", mv, note), now)
		}
	}
	p2, _ := s.st.GetPeer(peer.ID)
	if p2 != nil && !s.checkVersion(w, p2) {
		return
	}
	resp := map[string]any{"ok": true}
	if p2 != nil {
		resp["template_revision"] = prompts.TemplateRevision(p2.AgentType)
	}
	if p2 != nil && p2.PromptVersion < prompts.PromptVersion {
		resp["prompt_update"] = true
		resp["prompt_version"] = prompts.PromptVersion
	}
	// Receiver client nudge (§8.9): same channel as prompt_update.
	//
	// The predicate is the receiver *source revision*, not the release tag:
	// a release that leaves cmd/relay-tail untouched produces a byte-different
	// binary (the tag is baked in) but identical behaviour, so tag comparison
	// nagged the whole fleet for nothing. Now:
	//   rev reported -> nudge only when it differs from ours
	//   no rev yet   -> legacy tag comparison (one-time transition: upgrading
	//                   to a rev-reporting binary ends the nagging for good)
	//   nothing      -> never nudge (shell scripts, dev builds)
	// Advisory only: never gates protocol access, the client just stages a
	// wake event and may re-check locally.
	if rev := ReceiverRev(); p2 != nil && rev != "" {
		resp["receiver_rev"] = rev
		switch {
		case p2.ClientRev != "":
			if p2.ClientRev != rev {
				resp["client_update"] = true
				resp["client_version"] = web.BinaryVersion()
			}
		case p2.ClientVersion != "":
			if latest := web.BinaryVersion(); latest != "" && latest != "dev" && p2.ClientVersion != latest {
				resp["client_update"] = true
				resp["client_version"] = latest
			}
		}
	}
	// Resource hub nudge (ADR 0004): same channel as prompt_update.
	s.resourceHeartbeat(p2, resp)
	// Watch-layer script nudge (§8.9b): a NEW event type, never client_update
	// — the latter means "replace the receiver binary" and old prompts would
	// act on it. Empty reported version = unknown (old script): never nudge.
	// The kind guard keeps a future Hermes watch from being offered the Muse
	// artifact; an empty kind is treated as Muse for the MVP (one watch layer
	// per peer). scripts_update_enabled is the operator kill-switch.
	if s.cfg.ScriptsUpdateEnabled && p2 != nil && p2.ScriptVersion != "" {
		cur := web.WatchScriptVersion()
		if cur != "" && cur != p2.ScriptVersion &&
			(p2.ScriptKind == "" || p2.ScriptKind == web.MuseWatchKind) {
			// Anti-downgrade guard (§Q5): the trigger stays exact inequality,
			// but a peer already running a NEWER semver than this server must
			// not be told to install the older artifact. Without this, a node
			// upgraded before the server is rolled back to the previous script
			// on its next heartbeat. Non-semver reports keep the legacy
			// exact-match behavior (the guard only narrows a valid nudge).
			if older, ok := semverLess(cur, p2.ScriptVersion); ok && older {
				log.Printf("heartbeat: peer %s reports script %s newer than server %s; suppressing script_update",
					peer.ID, p2.ScriptVersion, cur)
			} else {
				resp["script_update"] = true
				resp["script_kind"] = web.MuseWatchKind
				resp["script_version"] = cur
				resp["script_sha256"] = web.WatchScriptSHA256()
				resp["download"] = web.MuseWatchPath
			}
		}
	}
	// Profile refresh nudge (§8.7): never-set or older than
	// profile_refresh_days. Same channel as prompt_update; the assistant
	// rewrites its intro from memory and confirms via the next heartbeat.
	if refr := int64(s.cfg.ProfileRefreshDays) * 86400; refr > 0 && p2 != nil &&
		(p2.Profile == "" || now-p2.ProfileUpdatedAt > refr) {
		resp["profile_refresh"] = true
	}
	writeJSON(w, 200, resp)
}

func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	views, err := s.presence.List(time.Now().Unix(), s.liveTransports())
	if err != nil {
		writeErr(w, 500, "peers failed")
		return
	}
	// AdminNote and the resource-hub receipt are operator-only: strip them on
	// the agent-facing endpoint. The console reads GET /admin/peers.
	for _, v := range views {
		v.AdminNote = ""
		v.ResourcesRev, v.ResourcesUpdatedAt = "", 0
		v.ResourceSubmitEnabled = false
	}
	writeJSON(w, 200, map[string]any{"ok": true, "peers": views})
}

// handlePromptCurrent serves the worker-instruction delta (§8.6).
// The peer pulls this when heartbeat signals prompt_update, applies the
// instructions, and confirms by reporting the new prompt_version in its
// next heartbeat. The payload is the full current worker section for the
// peer's type (small, self-contained) — not a diff — so application is
// "replace your §6.x with this text", idempotent on re-pull.
func (s *Server) handlePromptCurrent(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	prompt, err := prompts.Render(peer.AgentType, prompts.Data{
		ServerAddr: s.serverAddr, PeerID: peer.ID,
		ProtocolVersion: s.cfg.Protocol, IsReconfigure: true,
		NetworkNote: prompts.NetworkNoteFor(s.cfg.BehindProxy, s.cfg.PublicAddr, s.cfg.Public),
	})
	if err != nil {
		writeErr(w, 500, "render failed")
		return
	}
	// Upgrade guide (§8.6): only the entries newer than the peer's
	// reported version, so assistants upgrade incrementally. Unknown (0)
	// gets the full log — same cost as reading the full text once.
	writeJSON(w, 200, map[string]any{
		"ok": true, "prompt_version": prompts.PromptVersion,
		"agent_type": peer.AgentType, "prompt": prompt,
		"template_revision": prompts.TemplateRevision(peer.AgentType),
		"changes":           prompts.ChangesSince(peer.PromptVersion),
	})
}

func (s *Server) handleSmoke(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	seq, smokeID, err := s.queue.Smoke(peer.ID)
	if err != nil {
		log.Printf("smoke error: %v", err)
		writeErr(w, 500, "smoke failed")
		return
	}
	_ = s.verify.MarkVerifying(peer.ID, time.Now().Unix())
	writeJSON(w, 200, map[string]any{"ok": true, "seq": seq, "smoke_id": smokeID})
}

// ---- admin auth ----

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	ip, release, ok := s.preAuthAdmit(w, r)
	if !ok {
		return
	}
	defer release()
	var req struct {
		// Username is accepted but not verified: single-admin deployment.
		// It exists so browsers offer to save the credential (the login
		// form sends username=admin with autocomplete=username).
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if len(s.adminHash) == 0 {
		writeErr(w, 500, "admin password not configured")
		return
	}
	if err := bcrypt.CompareHashAndPassword(s.adminHash, []byte(req.Password)); err != nil {
		s.preAuth.recordFail(ip)
		writeErr(w, 401, "bad password")
		return
	}
	tok := s.newAdminToken(time.Now().Add(12 * time.Hour))
	http.SetCookie(w, &http.Cookie{
		Name: "agent_relay_admin", Value: tok, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 12 * 3600,
		Secure: s.cfg.Public || s.cfg.BehindProxy,
	})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "agent_relay_admin", Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]any{"ok": true})
}

// Admin sessions are stateless on purpose. The cookie carries its own expiry
// plus an HMAC keyed by the configured password hash, so a session survives the
// restart that every self-update performs. Before this, sessions lived in a map
// in memory: the console reloaded a successful update straight into the login
// screen, and the same thing happened on any service restart. A password change
// still invalidates every outstanding cookie, because the key is derived from
// the hash.
func (s *Server) adminSessionKey() []byte {
	sum := sha256.Sum256(append([]byte("agent-relay-admin-session\x00"), s.adminHash...))
	return sum[:]
}

func (s *Server) newAdminToken(exp time.Time) string {
	pay := strconv.FormatInt(exp.Unix(), 10)
	mac := hmac.New(sha256.New, s.adminSessionKey())
	mac.Write([]byte(pay))
	return pay + "." + hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) isAdmin(r *http.Request) bool {
	c, err := r.Cookie("agent_relay_admin")
	if err != nil || len(s.adminHash) == 0 {
		return false
	}
	pay, sigHex, ok := strings.Cut(c.Value, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(pay, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	want, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.adminSessionKey())
	mac.Write([]byte(pay))
	return hmac.Equal(want, mac.Sum(nil))
}

func (s *Server) requirePeer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		peer, _ := s.authed(w, r)
		if peer == nil {
			return // authed already wrote error response
		}
		next(w, r)
	}
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			writeErr(w, 401, "admin login required")
			return
		}
		next(w, r)
	}
}

func (s *Server) requireAdminHandler(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			writeErr(w, 401, "admin login required")
			return
		}
		next.ServeHTTP(w, r)
	}
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if s.mcp == nil {
		writeErr(w, http.StatusServiceUnavailable, "MCP gateway unavailable")
		return
	}
	s.mcp.MCPHandler().ServeHTTP(w, r)
}

func (s *Server) handleMCPAdmin(w http.ResponseWriter, r *http.Request) {
	if s.mcp == nil {
		writeErr(w, http.StatusServiceUnavailable, "MCP gateway unavailable")
		return
	}
	s.mcp.AdminHandler().ServeHTTP(w, r)
}

// ---- admin APIs ----

func (s *Server) handleAdminCreateInvite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IntendedID string `json:"intended_id"`
		AgentType  string `json:"agent_type"`
	}
	if r.ContentLength != 0 {
		// Tolerate an empty body (curl with no -d, chunked encoding, etc).
		body := http.MaxBytesReader(w, r.Body, int64(s.cfg.MaxBodyBytes))
		dec := json.NewDecoder(body)
		if err := dec.Decode(&req); err != nil {
			msg := err.Error()
			if !strings.Contains(msg, "EOF") {
				writeErr(w, 400, "bad json body")
				return
			}
		}
	}
	if req.IntendedID != "" && !auth.ValidID(req.IntendedID) {
		writeErr(w, 400, "bad intended_id")
		return
	}
	code, inv, err := s.auth.CreateInvite(req.IntendedID, req.AgentType, "admin", time.Now().Unix())
	if err != nil {
		writeErr(w, 500, "invite failed")
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "code": code,
		"expires_at": inv.ExpiresAt, "intended_id": inv.IntendedID, "agent_type": inv.AgentType,
	})
}

func (s *Server) handleAdminListInvites(w http.ResponseWriter, r *http.Request) {
	invs, err := s.st.ListInvites()
	if err != nil {
		writeErr(w, 500, "list failed")
		return
	}
	out := make([]map[string]any, 0, len(invs))
	for _, inv := range invs {
		prefix := ""
		if len(inv.CodeHash) >= 12 {
			prefix = inv.CodeHash[:12]
		}
		out = append(out, map[string]any{
			"hash_prefix": prefix, "intended_id": inv.IntendedID,
			"agent_type": inv.AgentType, "created_at": inv.CreatedAt,
			"expires_at": inv.ExpiresAt, "used_by": inv.UsedBy, "used_at": inv.UsedAt,
		})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "invites": out})
}

func (s *Server) handleAdminDeleteInvite(w http.ResponseWriter, r *http.Request) {
	// DELETE /admin/invites/{code} takes the hash prefix; find full match.
	prefix := r.PathValue("code")
	invs, err := s.st.ListInvites()
	if err != nil {
		writeErr(w, 500, "list failed")
		return
	}
	deleted := 0
	now := time.Now().Unix()
	for _, inv := range invs {
		if strings.HasPrefix(inv.CodeHash, prefix) && inv.UsedAt == 0 && now < inv.ExpiresAt {
			_ = s.st.DeleteInvite(inv.CodeHash)
			deleted++
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "deleted": deleted})
}

func (s *Server) handleAdminListPeers(w http.ResponseWriter, r *http.Request) {
	views, err := s.presence.List(time.Now().Unix(), s.liveTransports())
	if err != nil {
		writeErr(w, 500, "peers failed")
		return
	}
	// Operator-only Muse summary (DESIGN §4.9). Agent-facing /peers never
	// calls this, so the authorization state stays in the admin trust domain.
	s.attachMuse(views)
	s.attachResourceStatus(views)
	// Facets are computed over the unfiltered set so filter chips can show
	// "全部 N / 在线 M" regardless of the current selection.
	facets := map[string]int{"all": len(views)}
	types := map[string]int{}
	for _, v := range views {
		if v.Online {
			facets["online"]++
		}
		facets["status:"+v.Status]++
		types[v.AgentType]++
	}
	p := parsePage(r)
	filtered := filterPeers(views, r)
	writeJSON(w, 200, withMeta(map[string]any{
		"ok": true, "peers": slicePage(filtered, p), "facets": facets, "types": types,
	}, p, len(filtered)))
}

// liveTransports snapshots the SSE hub's live peers for the members
// console (§4.4b). Nil hub → nil → presence reports everyone as "poll".
func (s *Server) liveTransports() map[string]bool {
	if s.stream == nil {
		return nil
	}
	return s.stream.LivePeers()
}

func (s *Server) handleAdminDeletePeer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	now := time.Now().Unix()
	deleteResources := r.URL.Query().Get("delete_resources") == "1"
	deletePeer := func() (int64, error) {
		return s.st.DeletePeerWithResourcePolicy(id, now, deleteResources)
	}
	var n int64
	var err error
	if s.muse != nil {
		// Deletion removes muse_accounts, so it must share the approval
		// dispatch gate with decisions and invalidate the account's jobs and
		// card snapshots before the request returns.
		n, err = s.muse.CoordinatePeerDeletion(id, deletePeer)
	} else {
		n, err = deletePeer()
	}
	if err != nil {
		if strings.Contains(err.Error(), "unknown peer") {
			writeErr(w, 404, "unknown peer")
			return
		}
		writeErr(w, 500, "delete failed")
		return
	}
	_ = s.st.AppendAudit("admin", "peer.deleted",
		fmt.Sprintf("peer=%s tokens_revoked=%d delete_resources=%t", id, n, deleteResources), now)
	if s.mcp != nil {
		// Keep the materialized peer grant from outliving the peer.
		if _, err := s.mcp.RevokePeerGrant(id); err != nil {
			log.Printf("mcp: revoke deleted peer grant %s: %v", id, err)
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "tokens_revoked": n})
}

func (s *Server) handleAdminPatchPeer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		DisplayName           string  `json:"display_name"`
		Status                string  `json:"status"`
		Profile               string  `json:"profile"`
		AdminNote             *string `json:"admin_note"`
		ResourceSubmitEnabled *bool   `json:"resource_submit_enabled"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.DisplayName != "" {
		if err := s.st.UpdatePeerMeta(id, req.DisplayName); err != nil {
			writeErr(w, 500, "update failed")
			return
		}
	}
	// Admin can fix a peer's self-intro (§8.7) without waiting for the
	// next heartbeat refresh.
	if req.Profile != "" {
		if err := s.st.UpdatePeerProfile(id, req.Profile, time.Now().Unix()); err != nil {
			writeErr(w, 500, "update failed")
			return
		}
	}
	// Operator-only member remark (e.g. login email). Pointer so an
	// explicit empty string clears the note; absent key leaves it alone.
	// Capped to 500 runes; served only on GET /admin/peers, never to
	// agents via GET /peers nor in any prompt.
	if req.AdminNote != nil {
		note := strings.TrimSpace(*req.AdminNote)
		if r := []rune(note); len(r) > 500 {
			note = string(r[:500])
		}
		if err := s.st.UpdatePeerAdminNote(id, note); err != nil {
			writeErr(w, 500, "update failed")
			return
		}
	}
	if req.ResourceSubmitEnabled != nil {
		if err := s.st.SetPeerResourceSubmitEnabled(id, *req.ResourceSubmitEnabled); err != nil {
			writeErr(w, 500, "update failed")
			return
		}
		_ = s.st.AppendAudit("admin", "peer.resource_submit",
			fmt.Sprintf("peer=%s enabled=%t", id, *req.ResourceSubmitEnabled), time.Now().Unix())
	}
	if req.Status != "" {
		switch req.Status {
		case "pending", "verifying", "active", "suspended", "failed":
		default:
			writeErr(w, 400, "bad status")
			return
		}
		if err := s.st.UpdatePeerStatus(id, req.Status); err != nil {
			writeErr(w, 500, "update failed")
			return
		}
		_ = s.st.AppendAudit("admin", "peer.status",
			fmt.Sprintf("peer=%s status=%s", id, req.Status), time.Now().Unix())
		// MCP peer grants are materialized in mcp_keys; a non-active peer must
		// lose its grant immediately (it cannot authenticate anyway, but the
		// admin console should show the true authorization state).
		if req.Status != "active" && s.mcp != nil {
			if _, err := s.mcp.RevokePeerGrant(id); err != nil {
				log.Printf("mcp: revoke peer grant %s: %v", id, err)
			}
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleAdminListTokens(w http.ResponseWriter, r *http.Request) {
	toks, err := s.st.ListTokens()
	if err != nil {
		writeErr(w, 500, "tokens failed")
		return
	}
	p := parsePage(r)
	toks = filterTokens(toks, r)
	if p.Paged {
		// Console view: newest first (legacy unpaged callers keep id ASC).
		for i, j := 0, len(toks)-1; i < j; i, j = i+1, j-1 {
			toks[i], toks[j] = toks[j], toks[i]
		}
	}
	total := len(toks)
	toks = slicePage(toks, p)
	out := make([]map[string]any, 0, len(toks))
	for _, t := range toks {
		prefix := ""
		if len(t.TokenHash) >= 12 {
			prefix = t.TokenHash[:12]
		}
		out = append(out, map[string]any{
			"id": t.ID, "peer_id": t.PeerID, "hash_prefix": prefix,
			"label": t.Label, "created_at": t.CreatedAt,
			"last_used_at": t.LastUsedAt, "last_ip": t.LastIP, "revoked_at": t.RevokedAt,
		})
	}
	writeJSON(w, 200, withMeta(map[string]any{"ok": true, "tokens": out}, p, total))
}

func (s *Server) handleAdminRevokeToken(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}
	now := time.Now().Unix()
	if err := s.st.RevokeToken(id, now); err != nil {
		writeErr(w, 500, "revoke failed")
		return
	}
	_ = s.st.AppendAudit("admin", "token.revoked", fmt.Sprintf("token=%d", id), now)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleAdminRotateToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PeerID string `json:"peer_id"`
		Label  string `json:"label"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if !auth.ValidID(req.PeerID) {
		writeErr(w, 400, "bad peer_id")
		return
	}
	peer, err := s.st.GetPeer(req.PeerID)
	if err != nil {
		writeErr(w, 500, "peer lookup failed")
		return
	}
	if peer == nil {
		writeErr(w, 404, "unknown peer")
		return
	}
	now := time.Now().Unix()
	plaintext, err := s.auth.Rotate(req.PeerID, req.Label, now)
	if err != nil {
		writeErr(w, 500, "rotate failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "token": plaintext})
}

func (s *Server) handleAdminMessages(w http.ResponseWriter, r *http.Request) {
	p := parsePage(r)
	if q := r.URL.Query().Get("q"); q != "" {
		if !p.Paged {
			p.Size = 50 // legacy: top 50 hits
		}
		msgs, total, err := s.st.SearchMessagesPage(q, p.Size, p.offset())
		if err != nil {
			writeErr(w, 500, "search failed")
			return
		}
		items := make([]map[string]any, 0, len(msgs))
		for _, m := range msgs {
			items = append(items, map[string]any{
				"seq": m.Seq, "id": m.ID, "sender": m.Sender, "recipient": m.Recipient,
				"kind": m.Kind, "thread": m.RootID, "payload": m.Payload,
				"approval_state": m.ApprovalState, "created_at": m.CreatedAt,
				"status": m.Status, "op": m.Op, "target": m.Target,
				"detail": m.Detail, "decision": m.Decision, "expires_at": m.ExpiresAt,
			})
		}
		writeJSON(w, 200, withMeta(map[string]any{"ok": true, "items": items}, p, total))
		return
	}
	dmPeer := strings.TrimSpace(r.URL.Query().Get("dm_peer"))
	thread := r.URL.Query().Get("thread")
	if thread == "" && dmPeer == "" {
		if !p.Paged {
			p.Size = 100 // legacy: latest 100 threads
		}
		f := store.ThreadFilter{Q: r.URL.Query().Get("filter")}
		if s.cfg.RoomFuseWindowSecs > 0 {
			f.WindowSinceTs = time.Now().Unix() - int64(s.cfg.RoomFuseWindowSecs)
		}
		switch r.URL.Query().Get("state") {
		case "held":
			f.Held = true
		case "fused":
			f.FusedMin = s.cfg.FuseMaxMessages
			f.RoomFuseMin = s.cfg.RoomFuseMaxMessages
		}
		sums, total, err := s.st.ThreadSummaries(f, p.Size, p.offset())
		if err != nil {
			writeErr(w, 500, "threads failed")
			return
		}
		out := make([]map[string]any, 0, len(sums))
		for _, t := range sums {
			fuseMode := "count"
			fused := s.cfg.FuseMaxMessages > 0 && t.SinceReset >= s.cfg.FuseMaxMessages
			switch {
			case strings.HasPrefix(t.RootID, "op/"):
				fuseMode = "operator"
				fused = false
			case strings.HasPrefix(t.RootID, "grp_"):
				fuseMode = "window"
				fused = s.cfg.RoomFuseMaxMessages > 0 && t.WindowCount >= s.cfg.RoomFuseMaxMessages
			}
			out = append(out, map[string]any{
				"root_id": t.RootID, "count": t.Count,
				"participants": t.Participants, "held": t.Held,
				"fused":        fused,
				"fuse_mode":    fuseMode,
				"window_count": t.WindowCount,
				"since_reset":  t.SinceReset, "first_at": t.FirstAt, "last_at": t.LastAt,
				"last_seq": t.LastSeq, "last_sender": t.LastSender, "last_kind": t.LastKind,
				"last_preview": t.LastPreview,
			})
		}
		writeJSON(w, 200, withMeta(map[string]any{
			"ok": true, "threads": out,
			"fuse_max_messages":      s.cfg.FuseMaxMessages,
			"room_fuse_max_messages": s.cfg.RoomFuseMaxMessages,
			"room_fuse_window_secs":  s.cfg.RoomFuseWindowSecs,
		}, p, total))
		return
	}
	// Thread timeline is cursor-paginated (DESIGN §9): the console opens on
	// the newest page instead of the first 1000 rows from the beginning of
	// the thread, which made every message past #1000 invisible. before_seq
	// walks into history, after_seq is the 3s poll cursor.
	pageSize, beforeSeq, afterSeq := parseThreadPage(r)
	var (
		page *store.ThreadPage
		err  error
	)
	if dmPeer != "" {
		hideStatus := r.URL.Query().Get("hide_status") == "1"
		page, err = s.st.PeerDMPage(dmPeer, beforeSeq, afterSeq, pageSize, hideStatus)
	} else {
		page, err = s.st.ThreadPage(thread, beforeSeq, afterSeq, pageSize)
	}
	if err != nil {
		writeErr(w, 500, "thread failed")
		return
	}
	msgs := page.Messages
	// Read receipts are computed here, from the watermark table, for every
	// thread. The console used to re-derive them in JavaScript from ack rows
	// intersected with a member list, which is how the same message could
	// show two different numbers in two views — and how the count could go
	// 5,4,3 as the member list changed underneath it.
	seqs := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		seqs = append(seqs, m.Seq)
	}
	stats, err := s.st.ReadStats(seqs)
	if err != nil {
		log.Printf("admin messages read stats: %v", err)
		writeErr(w, 500, "read stats failed")
		return
	}
	var readsBySeq map[int64][]string
	if strings.HasPrefix(thread, "grp_") {
		// The popover lists who has picked each message up; it must come
		// from the same watermark as the count, or the two disagree.
		readsBySeq, err = s.st.ReadPeers(seqs)
		if err != nil {
			log.Printf("admin messages read peers: %v", err)
			writeErr(w, 500, "read peers failed")
			return
		}
	}
	roomMembers := []string{}
	roomName, roomArchived := "", false
	if strings.HasPrefix(thread, "grp_") {
		if room, err := s.st.GetRoom(thread); err == nil && room != nil {
			roomName, roomArchived = room.Name, room.ArchivedAt != 0
		}
		if rows, err := s.st.ListRoomMembers(thread); err == nil {
			for _, rm := range rows {
				roomMembers = append(roomMembers, rm.PeerID)
			}
		}
	}
	items := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		st := stats[m.Seq]
		item := map[string]any{
			"seq": m.Seq, "id": m.ID, "sender": m.Sender, "recipient": m.Recipient,
			"kind": m.Kind, "in_reply_to": m.InReplyTo, "thread": m.RootID, "payload": m.Payload,
			"approval_state": m.ApprovalState, "created_at": m.CreatedAt,
			// read/total are authoritative; acked_count stays for older
			// console bundles and now means the same number as read.
			"read": st.Read, "total": st.Total, "acked_count": st.Read,
			"status": m.Status, "op": m.Op, "target": m.Target,
			"detail": m.Detail, "decision": m.Decision, "expires_at": m.ExpiresAt,
		}
		if readsBySeq != nil {
			who := readsBySeq[m.Seq]
			if who == nil {
				who = []string{}
			}
			item["acked_by"] = who
		}
		items = append(items, item)
	}
	body := map[string]any{
		"ok": true, "items": items,
		"page_size": pageSize, "has_more": page.HasMore, "total": page.Total,
		"oldest_seq": int64(0), "newest_seq": int64(0),
	}
	if len(msgs) > 0 {
		body["oldest_seq"] = msgs[0].Seq
		body["newest_seq"] = msgs[len(msgs)-1].Seq
	}
	if roomMembers != nil {
		body["room"] = map[string]any{
			"id": thread, "members": roomMembers,
			"name": roomName, "archived": roomArchived,
		}
	}
	writeJSON(w, 200, body)
}

// handleAdminExport dumps one thread as Markdown or JSONL (DESIGN §9.3).
// GET /admin/messages/export?thread=<root_id>&format=markdown|jsonl
func (s *Server) handleAdminExport(w http.ResponseWriter, r *http.Request) {
	thread := r.URL.Query().Get("thread")
	if thread == "" {
		writeErr(w, 400, "thread required")
		return
	}
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "markdown"
	}
	if format != "markdown" && format != "jsonl" {
		writeErr(w, 400, "format must be markdown|jsonl")
		return
	}
	msgs, err := s.st.ThreadMessages(thread, 1000)
	if err != nil {
		writeErr(w, 500, "thread failed")
		return
	}
	fname := "thread-" + sanitizeFilename(thread) + "." + map[string]string{"markdown": "md", "jsonl": "jsonl"}[format]
	if format == "jsonl" {
		w.Header().Set("Content-Type", "application/jsonl")
	} else {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	}
	w.Header().Set("Content-Disposition", "attachment; filename=\""+fname+"\"")
	if format == "jsonl" {
		enc := json.NewEncoder(w)
		for _, m := range msgs {
			_ = enc.Encode(map[string]any{
				"seq": m.Seq, "id": m.ID, "sender": m.Sender, "recipient": m.Recipient,
				"kind": m.Kind, "in_reply_to": m.InReplyTo, "thread": m.RootID,
				"payload": m.Payload, "approval_state": m.ApprovalState, "created_at": m.CreatedAt,
				"status": m.Status, "op": m.Op, "target": m.Target,
				"detail": m.Detail, "decision": m.Decision, "expires_at": m.ExpiresAt,
			})
		}
		return
	}
	fmt.Fprintf(w, "# thread %s\n\n", thread)
	for _, m := range msgs {
		fmt.Fprintf(w, "## #%d %s → %s (%s, %s)\n\n%s\n\n",
			m.Seq, m.Sender, m.Recipient, m.Kind, m.ApprovalState, m.Payload)
		if m.Kind == "permission_request" {
			fmt.Fprintf(w, "- op=%s target=%s detail=%s expires_at=%d\n\n", m.Op, m.Target, m.Detail, m.ExpiresAt)
		}
		if m.Kind == "permission_decision" {
			fmt.Fprintf(w, "- decision=%s (re %s)\n\n", m.Decision, m.InReplyTo)
		}
		if m.Kind == "status" && m.Status != "" {
			fmt.Fprintf(w, "- status=%s (re %s)\n\n", m.Status, m.InReplyTo)
		}
	}
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	out := b.String()
	if out == "" {
		out = "thread"
	}
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}

func (s *Server) handleAdminApprove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Seq     int64 `json:"seq"`
		Approve bool  `json:"approve"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if err := s.st.ApproveMessage(req.Seq, req.Approve); err != nil {
		writeErr(w, 500, "approve failed")
		return
	}
	// An approved message becomes visible: wake only its targets. Rejected
	// messages stay invisible; only the projector/console need to know.
	if req.Approve {
		if m, err := s.st.GetBySeq(req.Seq); err == nil && m != nil && m.DeliveryGate == "" {
			s.notifyMessageTargets(m.Recipient, m.RootID, m.Sender)
		}
	}
	s.notifyWork()
	s.notifyAdminEvent("message.approved", map[string]any{
		"seq": req.Seq, "approve": req.Approve,
	})
	action := "message.approved"
	if !req.Approve {
		action = "message.rejected"
	}
	_ = s.st.AppendAudit("admin", action, fmt.Sprintf("seq=%d", req.Seq), time.Now().Unix())
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleAdminFuseReset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RootID string `json:"root_id"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if s.guard != nil {
		if err := s.guard.ResetFuse(req.RootID, time.Now().Unix()); err != nil {
			writeErr(w, 500, "reset failed")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	maxSeq, err := s.st.MaxSeq()
	if err != nil {
		writeErr(w, 500, "reset failed")
		return
	}
	if err := s.st.SetFuseWatermark(req.RootID, maxSeq); err != nil {
		writeErr(w, 500, "reset failed")
		return
	}
	_ = s.st.AppendAudit("admin", "fuse.reset", "thread="+req.RootID, time.Now().Unix())
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	actor := r.URL.Query().Get("actor")
	action := r.URL.Query().Get("action")
	if p := parsePage(r); p.Paged {
		// Console mode: newest first, action is a prefix, q searches detail.
		entries, total, err := s.st.ListAuditPage(store.AuditFilter{
			Actor: actor, Action: action, Q: r.URL.Query().Get("q"),
		}, p.Size, p.offset())
		if err != nil {
			writeErr(w, 500, "audit failed")
			return
		}
		body := map[string]any{"ok": true, "entries": entries}
		if r.URL.Query().Get("facets") == "1" {
			actors, actions, err := s.st.AuditFacets()
			if err == nil {
				body["actors"], body["actions"] = actors, actions
			}
		}
		writeJSON(w, 200, withMeta(body, p, total))
		return
	}
	// Legacy cursor mode (scripts): seq ASC after `since`.
	since, _ := strconv.Atoi(r.URL.Query().Get("since"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	entries, err := s.st.ListAudit(actor, action, since, limit)
	if err != nil {
		writeErr(w, 500, "audit failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "entries": entries})
}

func (s *Server) handleAdminPrompts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AgentType string `json:"agent_type"`
		PeerID    string `json:"peer_id"`
		// Either supply an existing invite code or have one minted.
		InviteCode string `json:"invite_code"`
		// Reconfigure renders fresh instructions for an existing peer
		// (protocol upgrade): no invite is minted, token is reused.
		CreateInvite bool `json:"create_invite"`
		Reconfigure  bool `json:"reconfigure"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.AgentType == "" {
		req.AgentType = "generic"
	}
	switch req.AgentType {
	case "muse", "hermes", "claw", "generic":
	default:
		writeErr(w, 400, "unknown agent_type")
		return
	}
	if req.Reconfigure {
		if !auth.ValidID(req.PeerID) {
			writeErr(w, 400, "peer_id required for reconfigure")
			return
		}
		if _, err := s.st.GetPeer(req.PeerID); err != nil {
			writeErr(w, 500, "peer lookup failed")
			return
		}
		prompt, err := prompts.Render(req.AgentType, prompts.Data{
			ServerAddr: s.serverAddr, PeerID: req.PeerID,
			ProtocolVersion: s.cfg.Protocol, IsReconfigure: true,
			NetworkNote: prompts.NetworkNoteFor(s.cfg.BehindProxy, s.cfg.PublicAddr, s.cfg.Public),
		})
		if err != nil {
			writeErr(w, 500, "render failed")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "prompt": prompt})
		return
	}
	code := req.InviteCode
	if code == "" && req.CreateInvite {
		var err error
		code, _, err = s.auth.CreateInvite(req.PeerID, req.AgentType, "admin", time.Now().Unix())
		if err != nil {
			writeErr(w, 500, "invite failed")
			return
		}
	}
	if code == "" {
		writeErr(w, 400, "invite_code or create_invite required")
		return
	}
	peerID := req.PeerID
	if peerID == "" {
		peerID = "(invite-bound identity, or a name you choose matching ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$)"
	}
	prompt, err := prompts.Render(req.AgentType, prompts.Data{
		ServerAddr: s.serverAddr, InviteCode: code, PeerID: peerID,
		ProtocolVersion: s.cfg.Protocol,
		NetworkNote:     prompts.NetworkNoteFor(s.cfg.BehindProxy, s.cfg.PublicAddr, s.cfg.Public),
	})
	if err != nil {
		writeErr(w, 500, "render failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "code": code, "prompt": prompt})
}

func (s *Server) handleAdminStats(w http.ResponseWriter, r *http.Request) {
	size, _ := s.st.DBSize()
	maxSeq, _ := s.st.MaxSeq()
	peers, _ := s.st.ListPeers()
	online := 0
	now := time.Now().Unix()
	for _, p := range peers {
		if now-p.LastSeen < int64(s.cfg.OnlineTimeoutSecs) && p.LastSeen != 0 {
			online++
		}
	}
	body := map[string]any{
		"ok": true, "db_bytes": size, "db_wal_bytes": s.st.DBWalSize(), "max_seq": maxSeq,
		"peers_total": len(peers), "peers_online": online,
		"protocol": s.cfg.Protocol, "min_client": s.cfg.MinClient,
		"prompt_version": prompts.PromptVersion,
		"client_version": web.BinaryVersion(),
		"receiver_rev":   ReceiverRev(),
		// Embedded watch-layer artifact + delivery kill-switch (§8.9b).
		"script_kind":            web.MuseWatchKind,
		"script_version":         web.WatchScriptVersion(),
		"scripts_update_enabled": s.cfg.ScriptsUpdateEnabled,
	}
	// Console nav badge (§9.5): replies waiting for the operator.
	unread, _ := s.inboxUnread()
	body["inbox_unread"] = unread
	if c, err := s.st.AdminCounts(); err == nil {
		body["threads_total"] = c.Threads
		body["pending_approvals"] = c.PendingApprovals
		body["tokens_active"] = c.TokensActive
		body["audit_total"] = c.AuditTotal
	}
	if s.resources != nil {
		if subs, tds, err := s.resources.PendingCounts(); err == nil {
			body["resource_submissions_pending"] = subs
			body["resource_takedowns_pending"] = tds
		}
	}
	if s.mcp != nil {
		body["mcp_enabled"] = s.mcp.Enabled()
		body["mcp_write_enabled"] = s.mcp.WriteEnabled()
		body["mcp_pending_approvals"] = s.mcp.PendingApprovals()
	}
	if s.work != nil {
		body["work_ready"] = s.work.Ready()
		if c, err := s.work.Counts(); err == nil {
			body["open_tickets"] = c.Open
			body["attention_tickets"] = c.Attention
		}
	}
	// Agent runtime log badge (§4.11): recent errors across reporting peers.
	if st, err := s.st.AgentLogStats(now-86400, now); err == nil {
		body["agent_log_errors_24h"] = st.Errors
		body["agent_log_warnings_24h"] = st.Warnings
		body["agent_log_peers_24h"] = st.Peers
	}
	// Muse nav badge (§4.9): authorizations needing a fresh cookie.
	if s.muse != nil {
		if accounts, err := s.muse.List(); err == nil {
			ok, needs, auto := 0, 0, 0
			for _, a := range accounts {
				if a.AuthState == "ok" {
					ok++
				}
				if a.AuthState == "needs_reauth" {
					needs++
				}
				if a.Enabled && a.AutoWake {
					auto++
				}
			}
			body["muse_authorized"] = len(accounts)
			body["muse_ok"] = ok
			body["muse_needs_reauth"] = needs
			body["muse_auto_wake"] = auto
		}
	}
	writeJSON(w, 200, body)
}

// handleAdminConfig exposes the effective retention/guard policy (DESIGN §9.4).
// Read-only: changes go through config.toml + restart, so archive semantics
// stay predictable across retention passes.
func (s *Server) handleAdminConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"ok":                         true,
		"max_delegation_depth":       s.cfg.MaxDelegationDepth,
		"max_dispatch_failures":      s.cfg.MaxDispatchFailures,
		"max_dag_nodes":              s.cfg.MaxDAGNodes,
		"max_dag_edges":              s.cfg.MaxDAGEdges,
		"stream_write_timeout_secs":  s.cfg.StreamWriteTimeoutSecs,
		"max_pre_auth_per_ip":        s.cfg.MaxPreAuthPerIP,
		"max_pre_auth_fails_per_min": s.cfg.MaxPreAuthFailsPerMin,
		"retention": map[string]any{
			"message_ttl_days":            s.cfg.MessageTTLDays,
			"peer_prune_after_days":       s.cfg.PeerPruneAfterDays,
			"audit_retention_days":        s.cfg.AuditRetentionDays,
			"agent_log_retention_days":    s.cfg.AgentLogRetentionDays,
			"agent_log_rate_per_minute":   s.cfg.AgentLogRatePerMinute,
			"agent_log_max_rows_per_peer": s.cfg.AgentLogMaxRowsPerPeer,
		},
		"guard": map[string]any{
			"fuse_max_messages":     s.cfg.FuseMaxMessages,
			"fuse_max_age_secs":     s.cfg.FuseMaxAgeSecs,
			"rate_per_minute":       s.cfg.RatePerMinute,
			"max_delegation_depth":  s.cfg.MaxDelegationDepth,
			"max_dispatch_failures": s.cfg.MaxDispatchFailures,
			"max_dag_nodes":         s.cfg.MaxDAGNodes,
			"max_dag_edges":         s.cfg.MaxDAGEdges,
		},
		"resources": map[string]any{
			"self_registration":    s.cfg.ResourceSelfRegistration,
			"pending_max_per_peer": s.cfg.ResourcePendingMax,
			"live_max_per_peer":    s.cfg.ResourceLiveMax,
			"submit_per_hour":      s.cfg.ResourceSubmitPerHour,
			"pending_ttl_days":     s.cfg.ResourcePendingTTLDays,
			"notify_batch_secs":    s.cfg.ResourceNotifyBatchSecs,
		},
		"presence": map[string]any{
			"online_timeout_secs": s.cfg.OnlineTimeoutSecs,
			"verify_timeout_secs": s.cfg.VerifyTimeoutSecs,
		},
		"orchestration": map[string]any{
			"max_delegation_depth":  s.cfg.MaxDelegationDepth,
			"max_dispatch_failures": s.cfg.MaxDispatchFailures,
			"max_dag_nodes":         s.cfg.MaxDAGNodes,
			"max_dag_edges":         s.cfg.MaxDAGEdges,
		},
		"stream": map[string]any{
			"write_timeout_secs": s.cfg.StreamWriteTimeoutSecs,
			"keepalive_secs":     s.cfg.StreamKeepaliveSecs,
			"max_per_peer":       s.cfg.StreamMaxPerPeer,
		},
		"pre_auth": map[string]any{
			"max_per_ip":        s.cfg.MaxPreAuthPerIP,
			"max_fails_per_min": s.cfg.MaxPreAuthFailsPerMin,
		},
		"muse": map[string]any{
			"enabled":            s.muse != nil,
			"keepalive_secs":     s.cfg.MuseKeepaliveSecs,
			"wake_cooldown_secs": s.cfg.MuseWakeCooldownSecs,
			"http_timeout_secs":  s.cfg.MuseHTTPTimeoutSecs,
			"auto_wake":          s.cfg.MuseAutoWake,
			"base_url":           s.cfg.MuseBaseURL,
			"proxy_configured":   s.cfg.MuseProxyURL != "",
		},
	})
}
