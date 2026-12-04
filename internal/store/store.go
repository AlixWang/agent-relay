// Package store owns all SQLite access (DESIGN §4.6).
// No other module may import database/sql or write SQL.
package store

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// ---- Domain types (DESIGN §5.1) ----

type Peer struct {
	ID               string
	DisplayName      string
	AgentType        string
	ProtocolVer      int
	Capabilities     string // JSON
	Status           string // pending|verifying|active|suspended|failed
	CreatedAt        int64
	LastSeen         int64
	PromptVersion    int    // worker-instruction revision the peer runs (§8.6)
	PromptUpdatedAt  int64  // when the peer confirmed the current revision
	Profile          string // self-reported capabilities + usual tasks (§8.7)
	ProfileUpdatedAt int64  // when the profile was last set/refreshed
	ClientVersion    string // receiver client version tag (§8.9); "" = not reporting
	ClientUpdatedAt  int64  // when the client version was last reported
	ClientRev        string // receiver source revision (§8.9); "" = not reporting
	// Script version self-report (§8.9b): which watch-layer artifact the
	// peer runs. Kind is scoped (muse-watch / hermes-watch / …) because one
	// peer has at most one watch layer. Version "" = unknown (old script),
	// never nudged. The server's own version is parsed from the embedded
	// artifact at runtime, never stored here.
	ScriptKind      string
	ScriptVersion   string
	ScriptUpdatedAt int64
	// Memory reconciliation (§8.6, prompt v11): the assistant's own summary
	// of which relay rules it purged from memory, and for which revision.
	MemoryNote         string
	MemoryVersion      int
	MemoryReconciledAt int64
	// AdminNote is an operator-only remark (e.g. login email) for the
	// members console. Never exposed to agents (GET /peers strips it).
	AdminNote string
	// ResourcesRev is the resource-hub manifest digest the assistant last
	// applied (§4.12, ADR 0004); "" = not reporting.
	ResourcesRev       string
	ResourcesUpdatedAt int64
	// ResourceSubmitEnabled gates the self-service submission endpoints
	// (ADR 0006). Admin-only policy; never exposed on GET /peers.
	ResourceSubmitEnabled bool
}

type TokenRow struct {
	ID         int64  `json:"id"`
	PeerID     string `json:"peer_id"`
	TokenHash  string `json:"token_hash"`
	Label      string `json:"label"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
	LastIP     string `json:"last_ip"`
	RevokedAt  int64  `json:"revoked_at"`
}

type Invite struct {
	CodeHash   string
	IntendedID string
	AgentType  string
	CreatedBy  string
	CreatedAt  int64
	ExpiresAt  int64
	UsedBy     string
	UsedAt     int64
}

// ScopeKey returns the delivery scope a message belongs to. Scope is the
// unit of FIFO ordering and of read watermarks. Control-plane events
// (status, *_update) and informational system notices have no scope: they
// are delivered by their own heartbeat/notice paths and must never pin a
// read watermark. See DESIGN §5.4.
func ScopeKey(m *Message) string {
	switch m.Kind {
	// Control-plane events and informational notices are never acked by a
	// worker. Putting them in a scope would let one `system` roster notice
	// pin every member's watermark at 0 forever.
	case "status", "prompt_update", "client_update", "resources_update", "system":
		return ""
	}
	// Room messages carry the room alias as their root id (guard.resolveRoot
	// returns env.To for a room target). Identify the room before the generic
	// thread branch, otherwise every room message becomes thread:grp_* and
	// the room membership checks in ReadStats never run.
	if strings.HasPrefix(m.RootID, "grp_") {
		return "room:" + m.RootID
	}
	if m.RootID != "" {
		return "thread:" + m.RootID
	}
	if strings.HasPrefix(m.Recipient, "grp_") {
		return "room:" + m.Recipient
	}
	a, b := m.Sender, m.Recipient
	if a > b {
		a, b = b, a
	}
	return "dm:" + a + "|" + b
}

type Message struct {
	Seq              int64
	ID               string
	Sender           string
	Recipient        string
	Kind             string // task|result|chat|system|status|permission_request|permission_decision
	InReplyTo        string
	RootID           string
	RequiresApproval bool
	ApprovalState    string // n/a|pending|approved|rejected
	Payload          string
	CreatedAt        int64
	// Execution-state handshake (§6.5). Only set on the new kinds:
	// status → Status; permission_request → Op/Target/Detail + ExpiresAt;
	// permission_decision → Decision.
	Status    string
	Op        string
	Target    string
	Detail    string
	Decision  string // allow|deny
	ExpiresAt int64
	// Orchestration metadata (ADR-0009, Phase 2/3). RunID/ParentTaskID tie a
	// task to its Run and parent; DependsOnJSON is the normalized dependency
	// list; AssignmentID/FenceEpoch are the sender's claimed generation;
	// DeliveryGate is the DAG delivery barrier ("" = deliverable);
	// WorkspaceHint is advisory executor context, never a path the relay owns.
	RunID         string
	ParentTaskID  string
	DependsOnJSON string
	AssignmentID  int64
	FenceEpoch    int64
	DeliveryGate  string
	WorkspaceHint string
}

// ThreadPage is one cursor page of a message thread. Messages are always
// oldest-first so callers can concatenate pages without re-sorting. HasMore
// points in the direction the caller asked for: older rows for the newest /
// before cursor page, newer rows for an after cursor page.
type ThreadPage struct {
	Messages []*Message
	Total    int
	HasMore  bool
}

// PermissionRequest is the server-side row for one permission_request
// message (request_id = message id). The decision CAS runs against this
// table: first decision wins, repeats are idempotent, flips are rejected.
type PermissionRequest struct {
	RequestID  string `json:"request_id"`
	Thread     string `json:"thread"`
	Requester  string `json:"requester"`
	Approver   string `json:"approver"`
	Status     string `json:"status"` // pending|allowed|denied|expired
	Op         string `json:"op"`
	Target     string `json:"target"`
	Detail     string `json:"detail"`
	CreatedAt  int64  `json:"created_at"`
	ExpiresAt  int64  `json:"expires_at"`
	DecidedAt  int64  `json:"decided_at"`
	DecisionID string `json:"decision_id"`
}

type AuditEntry struct {
	Seq    int64  `json:"seq"`
	Ts     int64  `json:"ts"`
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Detail string `json:"detail"`
}

// Store is the repository interface. Postgres can implement this later (P2)
// without touching any other module.
type Store interface {
	// peers
	CreatePeer(p *Peer) error
	GetPeer(id string) (*Peer, error)
	// FindPeerFold returns the peer whose id matches case-insensitively.
	// n is how many peers matched: 0 none, 1 the returned peer, >1 ambiguous
	// (the returned peer is one of them, unspecified). Exact-id lookup stays
	// GetPeer; this exists so a send can land on the id the peer registered
	// with when the sender's casing differs.
	FindPeerFold(id string) (p *Peer, n int, err error)
	ListPeers() ([]*Peer, error)
	UpdatePeerStatus(id, status string) error
	UpdatePeerMeta(id, displayName string) error
	UpdatePeerCapabilities(id string, protocolVer int, caps string) error
	// UpdatePeerProfile records a peer's self-reported profile (§8.7).
	// Empty profile keeps the stored value (same "not reporting" rule as
	// capabilities): only a non-empty string overwrites.
	UpdatePeerProfile(id, profile string, ts int64) error
	// UpdatePeerPrompt records a peer's confirmed worker-instruction
	// revision (§8.6). Only moves forward: stale replays are ignored.
	UpdatePeerPrompt(id string, promptVersion int, ts int64) error
	// UpdatePeerClientRev records the receiver source revision (§8.9): the
	// value the update nudge actually compares, so releases that do not
	// touch cmd/relay-tail never nag a current client.
	UpdatePeerClientRev(id, clientRev string, ts int64) error
	// UpdatePeerClient records the receiver client version (§8.9). Empty
	// keeps the stored value (shell scripts don't report); non-empty
	// overwrites unconditionally — client builds are opaque tags, not
	// ordered revisions, so no forward-only gate.
	UpdatePeerClient(id, clientVersion string, ts int64) error
	// UpdatePeerScript records the watch-layer script self-report (§8.9b):
	// kind + semantic version + when it was reported. Empty version means
	// "not reporting" and must not clobber a stored value.
	UpdatePeerScript(id, kind, version string, ts int64) error
	// UpdatePeerMemory records the assistant's memory-reconciliation report
	// (§8.6). Forward-only on version, same rule as UpdatePeerPrompt.
	UpdatePeerMemory(id, note string, version int, ts int64) error
	// UpdatePeerAdminNote records the operator-only member remark.
	// Admin console only; empty clears the note.
	UpdatePeerAdminNote(id, note string) error
	TouchPeer(id string, ts int64) error
	PrunePeers(olderThan int64) (int64, error)
	// DeletePeer removes the peer row, revokes all its tokens and clears
	// verify state in one transaction. Message history is intentionally
	// kept (threads stay readable, sender shown as-is).
	DeletePeer(id string, ts int64) (tokensRevoked int64, err error)
	// tokens
	CreateToken(peerID, hash, label string, ts int64) (int64, error)
	FindPeerByTokenHash(hash string) (*Peer, *TokenRow, error)
	ListTokens() ([]*TokenRow, error)
	ListTokensByPeer(peerID string) ([]*TokenRow, error)
	TouchToken(id int64, ts int64, ip string) error
	RevokeToken(id int64, ts int64) error
	// invites
	CreateInvite(inv *Invite) error
	GetInvite(codeHash string) (*Invite, error)
	ListInvites() ([]*Invite, error)
	RedeemInvite(codeHash string, peer *Peer, tokenHash string) error
	DeleteInvite(codeHash string) error
	// messages
	InsertMessage(m *Message) (int64, error)
	// InsertMessageWithPermission inserts a message and its permission row in
	// one transaction: either both exist or neither does. This closes the
	// half-write window between InsertMessage and CreatePermissionRequest.
	InsertMessageWithPermission(m *Message, pr *PermissionRequest) (int64, error)
	// SetMessageDeliveryGate clears or sets the DAG delivery barrier for one
	// message ("" = deliverable, deps_waiting/deps_failed = hidden).
	SetMessageDeliveryGate(seq int64, gate string) error
	GetBySenderID(sender, id string) (*Message, error)
	GetBySeq(seq int64) (*Message, error)
	GetByIDAnySender(id string) ([]*Message, error)
	VisibleTo(peerID string, since int64, limit int) ([]*Message, error)
	ThreadMessages(rootID string, limit int) ([]*Message, error)
	LastNInThread(rootID string, n int) ([]*Message, error)
	// ThreadPage returns one cursor page of a thread, always oldest-first.
	// afterSeq > 0 selects messages newer than that cursor (polling), and
	// HasMore then reports newer rows beyond the page. beforeSeq > 0 selects
	// messages older than that cursor; with neither cursor it returns the
	// newest page. HasMore in those two modes reports older rows beyond it.
	// Total is the thread's full row count, independent of the page.
	ThreadPage(rootID string, beforeSeq, afterSeq int64, limit int) (*ThreadPage, error)
	// LastNVisibleInThread is the room read-back (GET /messages/room): the
	// newest messages of a thread the peer may read, own messages included.
	LastNVisibleInThread(rootID, peerID string, n int) ([]*Message, error)
	LastNVisibleInThreadFiltered(rootID, peerID string, n int, includeStatus bool) ([]*Message, error)
	// PeerDMPage returns one cursor page across all operator DM threads for
	// peerID (legacy op/<peer> and per-round op/<peer>/<task_id>), oldest-first.
	PeerDMPage(peerID string, beforeSeq, afterSeq int64, limit int, hideStatus bool) (*ThreadPage, error)
	// LastHandshakeTs returns MAX(created_at) for a handshake slice of a
	// thread (kind='status' + status value, one sender). Zero when absent.
	// Used for the progress per-thread throttle (§6.5).
	LastHandshakeTs(rootID, sender, status string) (int64, error)
	// LastTaskHandshakeTs returns MAX(created_at) for a status on one task.
	LastTaskHandshakeTs(sender, inReplyTo, status string) (int64, error)
	CountTaskStatus(rootID, sender, inReplyTo, status string) (int, error)
	HasTaskTerminal(sender, inReplyTo string) (bool, error)
	ListStalledDirectTasks(olderThan, newerThan int64, limit int) ([]*Message, error)
	CountThreadSince(rootID string, sinceSeq int64) (int, error)
	ThreadOldestTs(rootID string) (int64, error)
	MaxSeq() (int64, error)
	ThreadRootsAfter(after string, limit int) ([]string, error)
	SearchMessages(query string, limit int) ([]*Message, error)
	ApproveMessage(seq int64, approved bool) error
	DeleteMessages(seqs []int64) error
	// work-item projection (docs/adr/0001-work-items-as-projection.md)
	CreateTicket(t *Ticket) error
	UpdateTicket(t *Ticket) error
	GetTicket(id int64) (*Ticket, error)
	ListTickets(f TicketFilter, limit, offset int) ([]*Ticket, int, error)
	TicketMessages(ticketID int64, limit int) ([]*Message, error)
	MessageTicket(seq int64) (int64, error)
	SetMessageTicket(seq, ticketID int64) error
	MessagesAfter(afterSeq int64, limit int) ([]*Message, error)
	ResetTickets() error
	PruneOrphanTickets() (int64, error)
	OpenTicketMessageSeqs(seqs []int64) (map[int64]bool, error)
	OpenTicketIDs() ([]int64, error)
	TicketHasOpenPermission(ticketID, now int64) (bool, error)
	PruneTickets(olderThan int64) (int64, error)
	TicketCounts(now, onlineSecs int64) (*TicketCounts, error)
	TicketStageCounts(now, onlineSecs int64) (map[string]int, error)
	TicketStats() (tickets, mappings int, err error)
	GetAssignment(id int64) (*TicketAssignment, error)
	LatestAssignment(ticketID int64) (*TicketAssignment, error)
	ListAssignments(ticketID int64) ([]*TicketAssignment, error)
	// Assignment generation state machine (ADR-0009 §2/§3).
	ClaimTicket(ticketID int64, peerID string, leaseSecs, now int64) (*TicketAssignment, error)
	RenewAssignment(ticketID int64, peerID string, assignmentID, fenceEpoch, leaseSecs, now int64) (*TicketAssignment, error)
	AbandonAssignment(ticketID int64, maxFailures int, now int64) (bool, error)
	PauseAssignmentLease(ticketID, now int64) error
	ResumeAssignmentLease(ticketID, now int64) error
	ExpireAssignmentLeasesWithTickets(now int64, maxFailures int) ([]int64, error)
	WasPriorAssignee(ticketID int64, peerID string) (bool, error)
	ClearAssignmentOutcome(ticketID, assignmentID int64) error
	// ListAssignmentsByTickets batch-loads assignment history for many tickets
	// (one query per 400 ids) so the console projection has no N+1.
	ListAssignmentsByTickets(ticketIDs []int64) (map[int64][]*TicketAssignment, error)
	EnsureAssignment(cmd AssignmentCommand) (*TicketAssignment, error)
	MarkAssignmentRunning(ticketID, now int64) error
	EndAssignments(ticketID int64, reason string, now int64) error
	ExpireAssignmentLeases(now int64) (int64, error)
	ReassignTicket(cmd AssignmentCommand) (*TicketAssignment, error)
	RecordTicketFailure(ticketID, assignmentID int64, outcome string, maxFailures int, now int64) (tripped bool, err error)
	ReopenTicket(ticketID int64, newAssignee string, leaseSecs, now int64) (*TicketAssignment, error)
	SetTicketDepsState(ticketID int64, depsState, messageGate, stage string, now int64) error
	CancelRunTickets(runID string, now int64) ([]int64, error)
	CountOrchestrationStats() (*OrchestrationStats, error)
	RequestDecisionGate(ticketID int64, requestedBy, reason string, now int64) (*Ticket, error)
	DecideDecisionGate(ticketID int64, approve bool, decidedBy, reason string, now int64) (*Ticket, error)
	GetIdempotencyKey(actor, key string) (*IdempotencyRecord, error)
	PutIdempotencyKey(r *IdempotencyRecord) error
	PruneIdempotencyKeys(olderThan int64) (int64, error)
	CountIdempotencyKeys() (int, error)
	SubscribeTicket(ticketID int64, threadRoot, mode string, now int64) error
	TicketSubscriptions(ticketID int64) ([]*TicketSubscription, error)
	// ListSubscriptionsByTickets batch-loads subscriptions for many tickets.
	ListSubscriptionsByTickets(ticketIDs []int64) (map[int64][]*TicketSubscription, error)
	// SubscribedAssigneesByThread returns the distinct assignees of open
	// tickets that follow rootID. Used for precise SSE wake-ups.
	SubscribedAssigneesByThread(rootID string) ([]string, error)
	PeerInThread(rootID, peerID string) (bool, error)
	// Runs and the task DAG (ADR-0009 §1).
	CreateRun(r *Run) error
	GetRun(id string) (*Run, error)
	ListRuns(status, participant string, limit, offset int) ([]*Run, error)
	UpdateRunStatus(id, status string, now, endedAt int64) error
	CountRunTickets(runID string) (int, error)
	CountRunEdges(runID string) (int, error)
	AddTicketDeps(ticketID int64, deps []TicketDep) error
	TicketDeps(ticketID int64) ([]*TicketDep, error)
	ListTicketDepsByTickets(ticketIDs []int64) (map[int64][]*TicketDep, error)
	ListRunDeps(runID string) ([]*TicketDep, error)
	DownstreamTicketIDs(upstreamID int64) ([]int64, error)
	WaitingDepTicketIDs() ([]int64, error)
	HasDependencyCycle(ticketID, dependsOnID int64) (bool, error)
	UpsertPolicyVersion(version, rules string, now int64) error
	GetPolicyVersion(version string) (*PolicyVersion, error)
	CreateMandate(m *Mandate) error
	GetMandate(ticketID int64) (*Mandate, error)
	// ListMandatesByTickets batch-loads mandates for many tickets.
	ListMandatesByTickets(ticketIDs []int64) (map[int64]*Mandate, error)
	EnqueueEffect(kind, key, payload string, now int64) error
	DueEffects(now int64, limit int) ([]*Effect, error)
	CompleteEffect(id int64) error
	FailEffect(id int64, msg string, nextAt int64) error
	// EffectStats returns pending/due/failed totals plus a per-kind health
	// map, including rows already due but not yet processed.
	EffectStats(now int64) (*EffectHealth, error)
	// RecordAuditAndEffect writes one audit row and one effect in a single
	// transaction, for intents whose trigger lives outside SQLite.
	RecordAuditAndEffect(actor, action, detail, kind, key, payload string, now int64) error
	UpsertPromptRevision(revision, agentType, baseRevision, content string, now int64) error
	ListPromptRevisions() ([]*PromptRevision, error)
	GetPromptRevision(revision string) (*PromptRevision, error)
	LatestPromptRevision(agentType string) (*PromptRevision, error)
	// permission handshake (§6.5)
	CreatePermissionRequest(pr *PermissionRequest) error
	GetPermissionRequest(requestID string) (*PermissionRequest, error)
	CountOpenPermissions(thread string, now int64) (int, error)
	// DecidePermission atomically inserts a decision message and CASes a
	// pending, unexpired row to decided. won=false (no insert) when the row
	// is missing, expired, or already decided — the caller re-reads the row
	// to distinguish duplicate-value idempotency from conflicting flips.
	DecidePermission(msg *Message, requestID, decision string, decidedAt int64) (won bool, err error)
	MarkPermissionExpired(requestID string, now int64) error
	PrunePermissions(olderThan int64) (int64, error)
	// acks
	Ack(seq int64, peerID string, ts int64) error
	IsAcked(seq int64, peerID string) (bool, error)
	AckedCount(seq int64) (int, error)
	// fuses (DESIGN §6.1 reset without deleting history)
	FuseWatermark(rootID string) (int64, error)
	SetFuseWatermark(rootID string, seq int64) error
	ClearFuseWatermark(rootID string) error
	// Delivery visibility (§4.4): one rule shared by VisibleTo, acking and any
	// future reader — see visibilityExpr.
	MessageVisibleTo(seq int64, peerID string) (bool, error)
	AckIfVisible(messageSeq int64, peerID string, ts int64) (bool, error)
	AcksForSeqs(seqs []int64) (map[int64][]string, error)
	// Read watermarks (§5.4): the contiguous position a peer has processed
	// in one scope. Scope-head delivery and server-side read counts derive
	// from this; the legacy VisibleTo cursor path stays ack-compatible.
	ReadWatermark(scope, peerID string) (int64, error)
	AdvanceReadWatermark(scope, peerID string, ts int64) (int64, error)
	ScopeHead(peerID string, limit int) ([]*Message, error)
	ReadStats(seqs []int64) (map[int64]ReadStat, error)
	ReadPeers(seqs []int64) (map[int64][]string, error)
	// rooms (§6.8): group chat as a routing alias with a member list.
	CreateRoom(r *Room) error
	GetRoom(id string) (*Room, error)
	ListRoomsWithStats(includeArchived bool) ([]*RoomStats, error)
	UpdateRoom(id, name, note string) error
	SetRoomArchived(id string, ts int64) error
	AddRoomMember(roomID, peerID string, startSeq, ts int64) error
	RemoveRoomMember(roomID, peerID string) error
	ListRoomMembers(roomID string) ([]*RoomMember, error)
	IsRoomMember(roomID, peerID string) (bool, error)
	// CountThreadWindow counts one thread's messages after the fuse watermark
	// and inside the time window. Shared by rooms and operator DMs: both are
	// one long-lived root, and a DM's two directions have different recipients,
	// so the count is by root_id rather than recipient.
	CountThreadWindow(rootID string, sinceSeq, sinceTs int64) (int, error)
	CountRoomMessagesSince(roomID string, sinceSeq, sinceTs int64) (int, error)
	// muse accounts (§4.9): one authorized muse.ai account per peer. Cookies
	// are opaque ciphertext; only internal/muse encrypts/decrypts them.
	CreateMuseAccount(a *MuseAccount) error
	GetMuseAccount(id string) (*MuseAccount, error)
	GetMuseAccountByPeer(peerID string) (*MuseAccount, error)
	ListMuseAccounts() ([]*MuseAccount, error)
	// ListMuseAccountsForPeerPrune lists the Muse accounts that PrunePeers
	// would delete for the same cutoff. The Muse service uses it to invalidate
	// approval dispatch before the retention transaction commits.
	ListMuseAccountsForPeerPrune(olderThan int64) ([]*MuseAccount, error)
	SaveMuseAccount(a *MuseAccount) error
	// SetMuseChatAccess writes the direct-chat administrator switch and its
	// audit row atomically. enabled_at/by reuse the legacy consent columns.
	SetMuseChatAccess(id string, enabled bool, at int64, by,
		actor, action, detail string, auditAt int64) error
	// SetMuseApprovalAccess writes the per-member runtime-approval switch and
	// its audit row in one transaction. It is independent of chat access.
	SetMuseApprovalAccess(id string, enabled bool, actor, action, detail string, auditAt int64) error
	// SetMuseChatStatus updates only last_chat_at/last_chat_status.
	SetMuseChatStatus(id string, at int64, status string) error
	DeleteMuseAccount(id string) error
	// resource hub (§4.12, ADR 0004/0005): content is opaque here; secret
	// encryption and hashing live in internal/resources.
	PutResource(rev *ResourceRevision, ownerPeer string) error
	GetResource(kind, name string) (*Resource, error)
	ListResources(kind string) ([]*Resource, error)
	ListGrantedResources(peerID string) ([]*Resource, error)
	DeleteResource(kind, name string) (bool, error)
	ListResourceRevisions(kind, name string) ([]*ResourceRevision, error)
	GrantResource(kind, name, peerID string, ts int64) error
	RevokeResource(kind, name, peerID string) (bool, error)
	ListResourceGrants(kind, name string) ([]*ResourceGrant, error)
	UpdatePeerResourcesRev(id, rev string, ts int64) error
	// self-service resource registration (§4.12, ADR 0006)
	CreateResourceSubmission(sub *ResourceSubmission) error
	GetResourceSubmission(id string) (*ResourceSubmission, error)
	ListResourceSubmissions(f ResourceSubmissionFilter) ([]*ResourceSubmission, int, error)
	UpdateResourceSubmissionStatus(id, status, note, reviewer string, reviewedAt int64, wipe bool) (bool, error)
	ReplacePendingResourceSubmission(id, description string, content []byte, contentHash string, now int64) error
	SupersedePendingResourceSubmission(id string, now int64) error
	ExpirePendingSubmissions(olderThan, now int64) (int64, error)
	CountResourceSubmissions(peerID, status string, since int64) (int, error)
	CountLiveResourcesOwnedBy(peerID string) (int, error)
	ApproveResourceSubmission(id, revisionID, approvedName, description, reviewer string, now int64) (*Resource, error)
	CreateResourceTakedown(t *ResourceTakedown) error
	GetResourceTakedown(id string) (*ResourceTakedown, error)
	HasPendingTakedown(kind, name string) (bool, error)
	ListResourceTakedowns(status, peer string, limit, offset int) ([]*ResourceTakedown, int, error)
	ResolveResourceTakedown(id, status, note, reviewer string, now int64) (bool, error)
	SetPeerResourceSubmitEnabled(peerID string, enabled bool) error
	TransferPeerResourceOwnership(peerID string, now int64) (int64, error)
	DeletePeerWithResourcePolicy(id string, ts int64, deleteResources bool) (int64, error)
	// settings + operator inbox (§9.5)
	GetSetting(key string) (string, error)
	SetSetting(key, value string, ts int64) error
	InboxMessages(limit, offset int) ([]*Message, int, error)
	CountInboxSince(seq int64) (int, error)
	InboxUnreadBySender(globalSeq int64, peerKeyPrefix string) (map[string]int, error)
	// verify (§8.4)
	SetSmoke(peerID, smokeID string, ts int64) error
	GetSmoke(peerID string) (smokeID string, ts int64, err error)
	ClearSmoke(peerID string) error
	// audit
	AppendAudit(actor, action, detail string, ts int64) error
	ListAudit(actor, action string, since, limit int) ([]*AuditEntry, error)
	PruneAudit(olderThan int64) (int64, error)
	// PurgeAuditNoise is a one-time, settings-guarded cleanup of legacy
	// muse.auto_wake success rows and all peer.offline rows (v1.10.1 noise
	// reduction). Subsequent calls are no-ops.
	PurgeAuditNoise(now int64) (*AuditNoisePurge, error)
	// PurgeLogNoiseV2 is a one-time, settings-guarded cleanup of legacy
	// thread.fuse_tripped storms, 502 dial noise, peer.offline,
	// retention.skipped, and info watchdog.daemon_started rows.
	PurgeLogNoiseV2(now int64) (*LogNoisePurge, error)
	// PurgeStatusSpamV1 is a one-time, settings-guarded cleanup of historical
	// repeated kind='status' storms (keeping the first and last row per group).
	PurgeStatusSpamV1(now int64) (*StatusSpamPurge, error)
	// Relay MCP gateway v5 (§2): external keys and peer grants share
	// mcp_keys; approvals are a CAS state machine; mcp_audit is separate
	// from audit_log (the gateway mirrors best-effort).
	CreateMCPKey(k *MCPKey) error
	GetMCPKey(id string) (*MCPKey, error)
	GetMCPKeyByHash(hash string) (*MCPKey, error)
	GetMCPPeerGrant(peerID string) (*MCPKey, error)
	ListMCPKeys() ([]*MCPKey, error)
	ListMCPPeerGrants() ([]*MCPKey, error)
	SaveMCPPeerGrant(k *MCPKey) (*MCPKey, error)
	UpdateMCPKeyScopes(id string, scopes []string) error
	UpdateMCPKeyUsage(id string, ts int64, ip string) error
	RevokeMCPKey(id string, ts int64) (bool, error)
	SetMCPKeyRevokedAt(id string, at int64) (bool, error)
	RotateMCPKey(oldID string, newKey *MCPKey, now, graceRevokeAt int64) (bool, error)
	CreateMCPApproval(a *MCPApproval) error
	GetMCPApproval(id string) (*MCPApproval, error)
	GetOpenMCPApproval(principal, serviceID, tool, paramsHash string) (*MCPApproval, error)
	ListMCPApprovals(f MCPApprovalFilter, limit, offset int) ([]*MCPApproval, int, error)
	CountMCPApprovals(status string) (int, error)
	CountPendingMCPApprovals(now int64) (int, error)
	ApproveMCPApproval(id string, now, executeBefore int64, by, note string) (bool, error)
	RejectMCPApproval(id string, now int64, by, note string) (bool, error)
	ClaimMCPApprovalExecution(id string, now int64) (bool, error)
	UpdateMCPApprovalOutcome(id, outcome, errCode string, upstreamStatus int) error
	ExpireMCPApproval(id string, now int64) (bool, error)
	ExpireDueMCPApprovals(now int64) ([]*MCPApproval, error)
	AppendMCPAudit(e *MCPAuditEntry) error
	ListMCPAudit(f MCPAuditFilter, limit, offset int) ([]*MCPAuditEntry, int, error)
	PruneMCPAudit(readBefore, writeBefore int64) (int64, error)
	TrimMCPAudit(maxRows int64) (int64, error)
	// agent runtime logs (DESIGN §4.11): uploaded diagnostics, not audit.
	InsertAgentLogs(events []*AgentLog) (accepted, duplicates int, err error)
	ListAgentLogsPage(f AgentLogFilter, limit, offset int) ([]*AgentLog, int, error)
	AgentLogFacets(f AgentLogFilter) (sources, events []string, levels map[string]int, err error)
	AgentLogStats(since, until int64) (*AgentLogStats, error)
	PruneAgentLogs(olderThan int64) (int64, error)
	TrimAgentLogs(peerID string, maxRows int) (int64, error)
	TrimAllAgentLogs(maxRows int) (int64, error)
	// console read models (admin_pages.go): paged, total-counted queries
	ThreadSummaries(f ThreadFilter, limit, offset int) ([]*ThreadSummary, int, error)
	SearchMessagesPage(query string, limit, offset int) ([]*Message, int, error)
	ListAuditPage(f AuditFilter, limit, offset int) ([]*AuditEntry, int, error)
	AuditFacets() (actors, actions []string, err error)
	AdminCounts() (*AdminCounts, error)
	// ops
	DBSize() (int64, error)
	DBWalSize() int64
	FreelistSize() (int64, error)
	CheckpointTruncate() error
	Vacuum() error
	Close() error
}

type sqliteStore struct {
	db   *sql.DB
	path string
	mu   sync.Mutex
}

func Open(path string) (Store, error) {
	dsn := "file:" + path + "?cache=shared"
	if path == ":memory:" {
		dsn = ":memory:"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON; PRAGMA journal_size_limit=8388608;`); err != nil {
		db.Close()
		return nil, fmt.Errorf("pragma: %w", err)
	}
	s := &sqliteStore{db: db, path: path}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *sqliteStore) migrate() error {
	if err := s.dropTokensFK(); err != nil {
		return err
	}
	s.dropConversationsV12()
	s.upgradeMCPIndexes()
	// Strip full-line comments so each semicolon chunk is one statement.
	var b strings.Builder
	for _, line := range strings.Split(schemaSQL, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	for _, stmt := range strings.Split(b.String(), ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := s.db.Exec(stmt); err != nil && !isDupErr(err) {
			return fmt.Errorf("migrate stmt %.60q: %w", stmt, err)
		}
	}
	if err := s.backfillScope(); err != nil {
		return err
	}
	return s.backfillWatermarks()
}

const (
	scopeBackfillKey     = "migrated.scope_v1"
	watermarkBackfillKey = "migrated.read_watermarks_v1"
)

// backfillScope assigns messages.scope to rows written before the column
// existed. It uses the same ScopeKey as the write path: re-deriving the rule
// in SQL is how the two drift apart.
//
// Control-plane rows intentionally keep scope="" — they are excluded from
// every scope-based query. A settings marker makes this a one-time migration
// instead of a full-table scan on every boot (and avoids the old '-' sentinel,
// which ScopeHead used to treat as a real scope).
func (s *sqliteStore) backfillScope() error {
	var done int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key=?`, scopeBackfillKey).Scan(&done); err == nil && done > 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Normalize scopes written by the first iteration of this change:
	// room messages were stored as thread:grp_* and control-plane rows as '-'.
	if _, err := tx.Exec(`UPDATE messages SET scope='room:' || substr(scope,8) WHERE scope LIKE 'thread:grp_%'`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET scope='' WHERE scope='-'`); err != nil {
		return err
	}

	rows, err := tx.Query(`SELECT seq,sender,recipient,kind,root_id FROM messages WHERE scope=''`)
	if err != nil {
		return err
	}
	type row struct {
		seq int64
		m   Message
	}
	var todo []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.seq, &r.m.Sender, &r.m.Recipient, &r.m.Kind, &r.m.RootID); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range todo {
		scope := ScopeKey(&r.m)
		if scope == "" {
			continue // control-plane: leave scope empty by design
		}
		if _, err := tx.Exec(`UPDATE messages SET scope=? WHERE seq=?`, scope, r.seq); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO settings(key,value,updated_at) VALUES(?, '1', ?)`,
		scopeBackfillKey, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// backfillWatermarks reconstructs the read frontier for databases that
// already contain ack rows from the pre-watermark protocol. Without this,
// every historical message would display "read 0" after an upgrade even
// though its ack rows are still present.
func (s *sqliteStore) backfillWatermarks() error {
	var done int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key=?`, watermarkBackfillKey).Scan(&done); err == nil && done > 0 {
		return nil
	}
	// Keep watermarks written by the first iteration of this change in sync
	// with the room scope rename above.
	if _, err := s.db.Exec(`UPDATE OR REPLACE peer_read_watermarks
		SET scope='room:' || substr(scope,8) WHERE scope LIKE 'thread:grp_%'`); err != nil {
		return err
	}
	rows, err := s.db.Query(`SELECT DISTINCT m.scope, a.peer_id
		FROM acks a JOIN messages m ON m.seq=a.message_seq
		WHERE m.scope != '' AND m.scope != '-'`)
	if err != nil {
		return err
	}
	type pair struct{ scope, peer string }
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.scope, &p.peer); err != nil {
			rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(pairs) == 0 {
		// A fresh database has no historical acks. Leave the marker unset so a
		// later direct Ack (used by tests and older callers) can still be
		// adopted on the next open.
		return nil
	}
	now := time.Now().Unix()
	for _, p := range pairs {
		if _, err := s.AdvanceReadWatermark(p.scope, p.peer, now); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO settings(key,value,updated_at) VALUES(?, '1', ?)`,
		watermarkBackfillKey, now)
	return err
}

func isDupErr(err error) bool {
	msg := err.Error()
	// "already exists" covers CREATE IF NOT EXISTS races; schema.sql also
	// carries ALTER TABLE ... ADD COLUMN for pre-existing databases, which
	// fail with "duplicate column name" on every boot after the first.
	return strings.Contains(msg, "already exists") || strings.Contains(msg, "duplicate column")
}

// dropConversationsV12 removes the v12 conversations leftovers once per
// database. v0.14.0 was never deployed, so this is a one-time cleanup, not a
// standing rule: running it on every boot made it a live hazard — any future
// messages.conv_id column would be silently dropped at startup, and the
// swallowed errors meant nobody would find out.
const dropConversationsV12Marker = "migrated.v12_drop"

func (s *sqliteStore) dropConversationsV12() {
	var done int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key=?`, dropConversationsV12Marker).Scan(&done); err != nil {
		return // settings not created yet on a brand-new database
	}
	if done > 0 {
		return
	}
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS conversation_members`,
		`DROP TABLE IF EXISTS conversations`,
		`ALTER TABLE messages DROP COLUMN conv_id`,
		`ALTER TABLE messages DROP COLUMN mentions`,
	} {
		_, _ = s.db.Exec(stmt)
	}
	_, _ = s.db.Exec(`INSERT OR IGNORE INTO settings(key,value,updated_at) VALUES(?, '1', ?)`,
		dropConversationsV12Marker, time.Now().Unix())
}

// dropTokensFK rebuilds the tokens table without the peers FK for databases
// created before the FK was removed from the schema. Tokens must outlive
// peers (DESIGN §10.2); otherwise PrunePeers fails on the FK and a whole
// retention pass aborts. New databases already match the schema: no-op.
func (s *sqliteStore) dropTokensFK() error {
	var sql string
	err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='tokens'`).Scan(&sql)
	if err != nil {
		return nil // table doesn't exist yet; fresh migrate creates it right
	}
	if !strings.Contains(sql, "REFERENCES") {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmts := []string{
		`CREATE TABLE tokens_new (id INTEGER PRIMARY KEY AUTOINCREMENT, peer_id TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE, label TEXT DEFAULT '', created_at INTEGER NOT NULL, last_used_at INTEGER DEFAULT 0, last_ip TEXT DEFAULT '', revoked_at INTEGER DEFAULT 0)`,
		`INSERT INTO tokens_new(id,peer_id,token_hash,label,created_at,last_used_at,last_ip,revoked_at) SELECT id,peer_id,token_hash,label,created_at,last_used_at,last_ip,revoked_at FROM tokens`,
		`DROP TABLE tokens`,
		`ALTER TABLE tokens_new RENAME TO tokens`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("drop tokens FK: %w", err)
		}
	}
	return tx.Commit()
}

// ---- peers ----

func (s *sqliteStore) CreatePeer(p *Peer) error {
	_, err := s.db.Exec(`INSERT INTO peers(id,display_name,agent_type,protocol_ver,capabilities,status,created_at,last_seen)
		VALUES(?,?,?,?,?,?,?,?)`, p.ID, p.DisplayName, p.AgentType, p.ProtocolVer, p.Capabilities, p.Status, p.CreatedAt, p.LastSeen)
	return err
}

func (s *sqliteStore) GetPeer(id string) (*Peer, error) {
	var p Peer
	err := s.db.QueryRow(`SELECT id,display_name,agent_type,protocol_ver,capabilities,status,created_at,last_seen,
		COALESCE(prompt_version,0),COALESCE(prompt_updated_at,0),
		COALESCE(profile,''),COALESCE(profile_updated_at,0),
		COALESCE(client_version,''),COALESCE(client_updated_at,0),COALESCE(client_rev,''),
		COALESCE(script_kind,''),COALESCE(script_version,''),COALESCE(script_updated_at,0),
		COALESCE(memory_note,''),COALESCE(memory_version,0),COALESCE(memory_reconciled_at,0),COALESCE(admin_note,''),
		COALESCE(resources_rev,''),COALESCE(resources_updated_at,0),COALESCE(resource_submit_enabled,1) FROM peers WHERE id=?`, id).
		Scan(&p.ID, &p.DisplayName, &p.AgentType, &p.ProtocolVer, &p.Capabilities, &p.Status, &p.CreatedAt, &p.LastSeen,
			&p.PromptVersion, &p.PromptUpdatedAt, &p.Profile, &p.ProfileUpdatedAt,
			&p.ClientVersion, &p.ClientUpdatedAt, &p.ClientRev,
			&p.ScriptKind, &p.ScriptVersion, &p.ScriptUpdatedAt,
			&p.MemoryNote, &p.MemoryVersion, &p.MemoryReconciledAt, &p.AdminNote,
			&p.ResourcesRev, &p.ResourcesUpdatedAt, &p.ResourceSubmitEnabled)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *sqliteStore) FindPeerFold(id string) (*Peer, int, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM peers WHERE id = ? COLLATE NOCASE`, id).Scan(&n); err != nil {
		return nil, 0, err
	}
	if n == 0 {
		return nil, 0, nil
	}
	var p Peer
	err := s.db.QueryRow(`SELECT id,display_name,agent_type,protocol_ver,capabilities,status,created_at,last_seen,
		COALESCE(prompt_version,0),COALESCE(prompt_updated_at,0),
		COALESCE(profile,''),COALESCE(profile_updated_at,0),
		COALESCE(client_version,''),COALESCE(client_updated_at,0),COALESCE(client_rev,''),
		COALESCE(script_kind,''),COALESCE(script_version,''),COALESCE(script_updated_at,0),
		COALESCE(memory_note,''),COALESCE(memory_version,0),COALESCE(memory_reconciled_at,0),COALESCE(admin_note,''),
		COALESCE(resources_rev,''),COALESCE(resources_updated_at,0),COALESCE(resource_submit_enabled,1)
		FROM peers WHERE id = ? COLLATE NOCASE ORDER BY id LIMIT 1`, id).
		Scan(&p.ID, &p.DisplayName, &p.AgentType, &p.ProtocolVer, &p.Capabilities, &p.Status, &p.CreatedAt, &p.LastSeen,
			&p.PromptVersion, &p.PromptUpdatedAt, &p.Profile, &p.ProfileUpdatedAt,
			&p.ClientVersion, &p.ClientUpdatedAt, &p.ClientRev,
			&p.ScriptKind, &p.ScriptVersion, &p.ScriptUpdatedAt,
			&p.MemoryNote, &p.MemoryVersion, &p.MemoryReconciledAt, &p.AdminNote,
			&p.ResourcesRev, &p.ResourcesUpdatedAt, &p.ResourceSubmitEnabled)
	if err != nil {
		return nil, n, err
	}
	return &p, n, nil
}

func (s *sqliteStore) ListPeers() ([]*Peer, error) {
	rows, err := s.db.Query(`SELECT id,display_name,agent_type,protocol_ver,capabilities,status,created_at,last_seen,
		COALESCE(prompt_version,0),COALESCE(prompt_updated_at,0),
		COALESCE(profile,''),COALESCE(profile_updated_at,0),
		COALESCE(client_version,''),COALESCE(client_updated_at,0),COALESCE(client_rev,''),
		COALESCE(script_kind,''),COALESCE(script_version,''),COALESCE(script_updated_at,0),
		COALESCE(memory_note,''),COALESCE(memory_version,0),COALESCE(memory_reconciled_at,0),COALESCE(admin_note,''),
		COALESCE(resources_rev,''),COALESCE(resources_updated_at,0),COALESCE(resource_submit_enabled,1) FROM peers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Peer
	for rows.Next() {
		var p Peer
		if err := rows.Scan(&p.ID, &p.DisplayName, &p.AgentType, &p.ProtocolVer, &p.Capabilities, &p.Status, &p.CreatedAt, &p.LastSeen,
			&p.PromptVersion, &p.PromptUpdatedAt, &p.Profile, &p.ProfileUpdatedAt,
			&p.ClientVersion, &p.ClientUpdatedAt, &p.ClientRev,
			&p.ScriptKind, &p.ScriptVersion, &p.ScriptUpdatedAt,
			&p.MemoryNote, &p.MemoryVersion, &p.MemoryReconciledAt, &p.AdminNote,
			&p.ResourcesRev, &p.ResourcesUpdatedAt, &p.ResourceSubmitEnabled); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

func (s *sqliteStore) UpdatePeerAdminNote(id, note string) error {
	_, err := s.db.Exec(`UPDATE peers SET admin_note=? WHERE id=?`, note, id)
	return err
}

func (s *sqliteStore) UpdatePeerStatus(id, status string) error {
	_, err := s.db.Exec(`UPDATE peers SET status=? WHERE id=?`, status, id)
	return err
}

func (s *sqliteStore) UpdatePeerMeta(id, displayName string) error {
	_, err := s.db.Exec(`UPDATE peers SET display_name=? WHERE id=?`, displayName, id)
	return err
}

func (s *sqliteStore) UpdatePeerCapabilities(id string, protocolVer int, caps string) error {
	_, err := s.db.Exec(`UPDATE peers SET protocol_ver=?, capabilities=? WHERE id=?`, protocolVer, caps, id)
	return err
}

func (s *sqliteStore) UpdatePeerProfile(id, profile string, ts int64) error {
	_, err := s.db.Exec(`UPDATE peers SET profile=?, profile_updated_at=? WHERE id=?`, profile, ts, id)
	return err
}

func (s *sqliteStore) UpdatePeerPrompt(id string, promptVersion int, ts int64) error {
	// Forward-only: a delayed heartbeat carrying an older revision must not
	// clobber a newer confirmation.
	_, err := s.db.Exec(`UPDATE peers SET prompt_version=?, prompt_updated_at=?
		WHERE id=? AND COALESCE(prompt_version,0)<=?`, promptVersion, ts, id, promptVersion)
	return err
}

func (s *sqliteStore) UpdatePeerClient(id, clientVersion string, ts int64) error {
	_, err := s.db.Exec(`UPDATE peers SET client_version=?, client_updated_at=? WHERE id=?`,
		clientVersion, ts, id)
	return err
}

func (s *sqliteStore) UpdatePeerClientRev(id, clientRev string, ts int64) error {
	_, err := s.db.Exec(`UPDATE peers SET client_rev=?, client_updated_at=? WHERE id=?`,
		clientRev, ts, id)
	return err
}

func (s *sqliteStore) UpdatePeerScript(id, kind, version string, ts int64) error {
	// Version is the identity; kind is descriptive and may be empty on an
	// older/foreign reporter. Callers guard empty version (unknown), but the
	// SQL guard keeps a direct caller from erasing a known version.
	_, err := s.db.Exec(`UPDATE peers SET script_kind=?, script_version=?, script_updated_at=?
		WHERE id=? AND ? <> ''`, kind, version, ts, id, version)
	return err
}

func (s *sqliteStore) UpdatePeerMemory(id, note string, version int, ts int64) error {
	_, err := s.db.Exec(`UPDATE peers SET memory_note=?, memory_version=?, memory_reconciled_at=?
		WHERE id=? AND COALESCE(memory_version,0)<=?`, note, version, ts, id, version)
	return err
}

func (s *sqliteStore) TouchPeer(id string, ts int64) error {
	_, err := s.db.Exec(`UPDATE peers SET last_seen=? WHERE id=?`, ts, id)
	return err
}

func (s *sqliteStore) PrunePeers(olderThan int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// A pruned peer's resource grants go with it: a later peer that
	// re-registers under the same id must be granted afresh.
	if _, err := tx.Exec(`DELETE FROM resource_grants WHERE peer_id IN
		(SELECT id FROM peers WHERE last_seen>0 AND last_seen<?)`, olderThan); err != nil {
		return 0, err
	}
	// Self-registered resources outlive their source peer (ADR 0006): move
	// them to the operator instead of deleting them, and withdraw any pending
	// submissions from that peer.
	if _, err := tx.Exec(`UPDATE resources SET owner_peer='' WHERE owner_peer IN
		(SELECT id FROM peers WHERE last_seen>0 AND last_seen<?)`, olderThan); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE resource_submissions SET status='withdrawn', review_note='source peer pruned',
		reviewed_by='system', reviewed_at=?, updated_at=?, content=x'' WHERE status='pending' AND submitted_by IN
		(SELECT id FROM peers WHERE last_seen>0 AND last_seen<?)`, olderThan, olderThan, olderThan); err != nil {
		return 0, err
	}
	// A pruned peer's Muse authorization (cookie ciphertext) must not linger.
	if _, err := tx.Exec(`DELETE FROM muse_accounts WHERE peer_id IN
		(SELECT id FROM peers WHERE last_seen>0 AND last_seen<?)`, olderThan); err != nil {
		return 0, err
	}
	// A pruned peer's MCP grant must not be inherited if the peer_id re-registers.
	if _, err := tx.Exec(`DELETE FROM mcp_keys WHERE principal_type='peer' AND peer_id IN
		(SELECT id FROM peers WHERE last_seen>0 AND last_seen<?)`, olderThan); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM peers WHERE last_seen>0 AND last_seen<?`, olderThan)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, tx.Commit()
}

func (s *sqliteStore) DeletePeer(id string, ts int64) (int64, error) {
	return s.DeletePeerWithResourcePolicy(id, ts, false)
}

// ---- tokens ----

func (s *sqliteStore) CreateToken(peerID, hash, label string, ts int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`INSERT INTO tokens(peer_id,token_hash,label,created_at) VALUES(?,?,?,?)`, peerID, hash, label, ts)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *sqliteStore) FindPeerByTokenHash(hash string) (*Peer, *TokenRow, error) {
	var t TokenRow
	err := s.db.QueryRow(`SELECT id,peer_id,token_hash,label,created_at,last_used_at,last_ip,revoked_at FROM tokens WHERE token_hash=?`, hash).
		Scan(&t.ID, &t.PeerID, &t.TokenHash, &t.Label, &t.CreatedAt, &t.LastUsedAt, &t.LastIP, &t.RevokedAt)
	if err == sql.ErrNoRows {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if t.RevokedAt != 0 {
		return nil, nil, nil
	}
	p, err := s.GetPeer(t.PeerID)
	if err != nil {
		return nil, nil, err
	}
	if p == nil {
		// Peer row pruned but token survives (DESIGN §10.2). Return the
		// token with a nil peer so the auth layer can recreate it.
		return nil, &t, nil
	}
	if p.Status == "suspended" {
		return nil, nil, nil
	}
	return p, &t, nil
}

func (s *sqliteStore) ListTokens() ([]*TokenRow, error) {
	rows, err := s.db.Query(`SELECT id,peer_id,token_hash,label,created_at,last_used_at,last_ip,revoked_at FROM tokens ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TokenRow
	for rows.Next() {
		var t TokenRow
		if err := rows.Scan(&t.ID, &t.PeerID, &t.TokenHash, &t.Label, &t.CreatedAt, &t.LastUsedAt, &t.LastIP, &t.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, &t)
	}
	return out, rows.Err()
}

func (s *sqliteStore) ListTokensByPeer(peerID string) ([]*TokenRow, error) {
	rows, err := s.db.Query(`SELECT id,peer_id,token_hash,label,created_at,last_used_at,last_ip,revoked_at FROM tokens WHERE peer_id=? ORDER BY id`, peerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TokenRow
	for rows.Next() {
		var t TokenRow
		if err := rows.Scan(&t.ID, &t.PeerID, &t.TokenHash, &t.Label, &t.CreatedAt, &t.LastUsedAt, &t.LastIP, &t.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, &t)
	}
	return out, rows.Err()
}

func (s *sqliteStore) TouchToken(id int64, ts int64, ip string) error {
	_, err := s.db.Exec(`UPDATE tokens SET last_used_at=?, last_ip=? WHERE id=?`, ts, ip, id)
	return err
}

func (s *sqliteStore) RevokeToken(id int64, ts int64) error {
	_, err := s.db.Exec(`UPDATE tokens SET revoked_at=? WHERE id=?`, ts, id)
	return err
}

// ---- invites ----

func (s *sqliteStore) CreateInvite(inv *Invite) error {
	_, err := s.db.Exec(`INSERT INTO invites(code_hash,intended_id,agent_type,created_by,created_at,expires_at,used_by,used_at)
		VALUES(?,?,?,?,?,?,?,?)`, inv.CodeHash, inv.IntendedID, inv.AgentType, inv.CreatedBy, inv.CreatedAt, inv.ExpiresAt, inv.UsedBy, inv.UsedAt)
	return err
}

func (s *sqliteStore) GetInvite(codeHash string) (*Invite, error) {
	var inv Invite
	err := s.db.QueryRow(`SELECT code_hash,intended_id,agent_type,created_by,created_at,expires_at,used_by,used_at FROM invites WHERE code_hash=?`, codeHash).
		Scan(&inv.CodeHash, &inv.IntendedID, &inv.AgentType, &inv.CreatedBy, &inv.CreatedAt, &inv.ExpiresAt, &inv.UsedBy, &inv.UsedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &inv, nil
}

func (s *sqliteStore) ListInvites() ([]*Invite, error) {
	rows, err := s.db.Query(`SELECT code_hash,intended_id,agent_type,created_by,created_at,expires_at,used_by,used_at FROM invites ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Invite
	for rows.Next() {
		var inv Invite
		if err := rows.Scan(&inv.CodeHash, &inv.IntendedID, &inv.AgentType, &inv.CreatedBy, &inv.CreatedAt, &inv.ExpiresAt, &inv.UsedBy, &inv.UsedAt); err != nil {
			return nil, err
		}
		out = append(out, &inv)
	}
	return out, rows.Err()
}

var (
	ErrInviteUnavailable = errors.New("invite unavailable")
	ErrPeerIDTaken       = errors.New("peer id already registered")
)

func (s *sqliteStore) RedeemInvite(codeHash string, peer *Peer, tokenHash string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	claim, err := tx.Exec(`UPDATE invites SET used_by=?, used_at=? WHERE code_hash=? AND used_at=0 AND used_by=''
		AND expires_at>=? AND (intended_id='' OR intended_id=?)`, peer.ID, peer.CreatedAt, codeHash, peer.CreatedAt, peer.ID)
	if err != nil {
		return err
	}
	count, err := claim.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrInviteUnavailable
	}
	created, err := tx.Exec(`INSERT INTO peers(id,agent_type,protocol_ver,capabilities,status,created_at)
		SELECT ?,?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM peers WHERE id=? COLLATE NOCASE)`,
		peer.ID, peer.AgentType, peer.ProtocolVer, peer.Capabilities, peer.Status, peer.CreatedAt, peer.ID)
	if err != nil {
		return err
	}
	count, err = created.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrPeerIDTaken
	}
	if _, err := tx.Exec(`INSERT INTO tokens(peer_id,token_hash,label,created_at) VALUES(?,?,'initial',?)`, peer.ID, tokenHash, peer.CreatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sqliteStore) DeleteInvite(codeHash string) error {
	_, err := s.db.Exec(`DELETE FROM invites WHERE code_hash=?`, codeHash)
	return err
}

// ---- messages ----

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *sqliteStore) InsertMessage(m *Message) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := insertMessageRow(s.db, m)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// InsertMessageWithPermission writes the message and its permission request in
// one transaction. The store holds a single SQLite connection (SetMaxOpenConns(1)),
// so every statement inside the transaction must go through tx — issuing a
// query on s.db before Commit would deadlock.
func (s *sqliteStore) InsertMessageWithPermission(m *Message, pr *PermissionRequest) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := insertMessageRow(tx, m)
	if err != nil {
		return 0, err
	}
	if pr != nil {
		if err := insertPermissionRequestRow(tx, pr); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// sqlExecer is the subset shared by *sql.DB and *sql.Tx, so the insert SQL
// exists once and the transactional and non-transactional paths cannot drift.
type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func insertMessageRow(e sqlExecer, m *Message) (sql.Result, error) {
	return e.Exec(`INSERT INTO messages(id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,status,op,target,detail,decision,expires_at,scope,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, m.ID, m.Sender, m.Recipient, m.Kind, m.InReplyTo, m.RootID, boolToInt(m.RequiresApproval), m.ApprovalState, m.Payload, m.CreatedAt,
		m.Status, m.Op, m.Target, m.Detail, m.Decision, m.ExpiresAt, ScopeKey(m),
		m.RunID, m.ParentTaskID, m.DependsOnJSON, m.AssignmentID, m.FenceEpoch, m.DeliveryGate, m.WorkspaceHint)
}

func insertPermissionRequestRow(e sqlExecer, pr *PermissionRequest) error {
	_, err := e.Exec(`INSERT INTO permission_requests(request_id,thread,requester,approver,status,op,target,detail,created_at,expires_at,decided_at,decision_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, pr.RequestID, pr.Thread, pr.Requester, pr.Approver, pr.Status,
		pr.Op, pr.Target, pr.Detail, pr.CreatedAt, pr.ExpiresAt, pr.DecidedAt, pr.DecisionID)
	return err
}

func scanMessage(rows *sql.Rows) (*Message, error) {
	var m Message
	var req int
	err := rows.Scan(&m.Seq, &m.ID, &m.Sender, &m.Recipient, &m.Kind, &m.InReplyTo, &m.RootID, &req, &m.ApprovalState, &m.Payload, &m.CreatedAt,
		&m.Status, &m.Op, &m.Target, &m.Detail, &m.Decision, &m.ExpiresAt,
		&m.RunID, &m.ParentTaskID, &m.DependsOnJSON, &m.AssignmentID, &m.FenceEpoch, &m.DeliveryGate, &m.WorkspaceHint)
	if err != nil {
		return nil, err
	}
	m.RequiresApproval = req != 0
	return &m, nil
}

func (s *sqliteStore) GetBySenderID(sender, id string) (*Message, error) {
	var m Message
	var req int
	err := s.db.QueryRow(`SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,
		status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint
		FROM messages WHERE sender=? AND id=?`, sender, id).
		Scan(&m.Seq, &m.ID, &m.Sender, &m.Recipient, &m.Kind, &m.InReplyTo, &m.RootID, &req, &m.ApprovalState, &m.Payload, &m.CreatedAt,
			&m.Status, &m.Op, &m.Target, &m.Detail, &m.Decision, &m.ExpiresAt,
			&m.RunID, &m.ParentTaskID, &m.DependsOnJSON, &m.AssignmentID, &m.FenceEpoch, &m.DeliveryGate, &m.WorkspaceHint)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.RequiresApproval = req != 0
	return &m, nil
}

func (s *sqliteStore) GetBySeq(seq int64) (*Message, error) {
	var m Message
	var req int
	err := s.db.QueryRow(`SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,
		status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint
		FROM messages WHERE seq=?`, seq).
		Scan(&m.Seq, &m.ID, &m.Sender, &m.Recipient, &m.Kind, &m.InReplyTo, &m.RootID, &req, &m.ApprovalState, &m.Payload, &m.CreatedAt,
			&m.Status, &m.Op, &m.Target, &m.Detail, &m.Decision, &m.ExpiresAt,
			&m.RunID, &m.ParentTaskID, &m.DependsOnJSON, &m.AssignmentID, &m.FenceEpoch, &m.DeliveryGate, &m.WorkspaceHint)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.RequiresApproval = req != 0
	return &m, nil
}

func (s *sqliteStore) GetByIDAnySender(id string) ([]*Message, error) {
	rows, err := s.db.Query(`SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,
		status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint
		FROM messages WHERE id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// visibilityExpr is the single source of truth for "which messages can a peer
// see" (DESIGN §4.4): direct, broadcast, a room the peer belongs to, or a
// ticket thread the peer is subscribed to as an executor. The subscription
// branch only admits a peer who was already a participant in that thread
// (sender or recipient of some message), so a ticket cannot expose a private
// conversation to a third party.
//
// Parameter order (eight peer ids): direct recipient, broadcast sender,
// room sender, room member, subscription sender filter, ticket assignee,
// participant sender, participant recipient.
func visibilityExprFor(alias string) string {
	return fmt.Sprintf(`((%[1]s.recipient = ?)
		  OR (%[1]s.recipient = '*' AND %[1]s.sender != ?)
		  OR (%[1]s.recipient LIKE 'grp_%%' AND %[1]s.sender != ? AND EXISTS (
		       SELECT 1 FROM room_members rm
		       WHERE rm.room_id = %[1]s.recipient AND rm.peer_id = ? AND rm.start_seq < %[1]s.seq))
		  OR (%[1]s.sender != ? AND EXISTS (
		       SELECT 1 FROM ticket_subscriptions ts
		       JOIN tickets t ON t.id = ts.ticket_id
		       WHERE ts.thread_root = %[1]s.root_id
		         AND t.assignee = ?
		         AND t.state = 'open'
		         AND ts.mode IN ('own','context')
		         AND EXISTS (
		           SELECT 1 FROM messages pm
		           WHERE pm.root_id = %[1]s.root_id
		             AND (pm.sender = ? OR pm.recipient = ?))))
		  )`, alias)
}

var visibilityExpr = visibilityExprFor("m")

// visibleSelect is the column list every message read shares.
const visibleSelect = `SELECT m.seq,m.id,m.sender,m.recipient,m.kind,m.in_reply_to,m.root_id,
		m.requires_approval,m.approval_state,m.payload,m.created_at,
		m.status,m.op,m.target,m.detail,m.decision,m.expires_at,
		m.run_id,m.parent_task_id,m.depends_on_json,m.assignment_id,m.fence_epoch,m.delivery_gate,m.workspace_hint
		FROM messages m`

// VisibleTo implements the per-identity delivery view (DESIGN §4.4):
// direct + broadcast + room membership, seq > since, not yet acked by the
// peer, not held in pending approval.
func (s *sqliteStore) VisibleTo(peerID string, since int64, limit int) ([]*Message, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.Query(visibleSelect+`
		WHERE m.seq > ?
		  AND m.delivery_gate = ''
		  AND m.approval_state NOT IN ('pending','rejected')
		  AND NOT EXISTS (SELECT 1 FROM acks a WHERE a.message_seq = m.seq AND a.peer_id = ?)
		  AND `+visibilityExpr+`
		ORDER BY m.seq ASC LIMIT ?`, since,
		peerID, // ack
		peerID, peerID, peerID, peerID, peerID, peerID, peerID, peerID,
		limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MessageVisibleTo reports whether one message is visible to peerID under the
// same rule VisibleTo uses. Acking goes through this, so a peer can never ack
// (and thereby silently swallow) a message it was not entitled to see.
func (s *sqliteStore) MessageVisibleTo(seq int64, peerID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages m
		WHERE m.seq = ?
		  AND m.delivery_gate = ''
		  AND m.approval_state NOT IN ('pending','rejected')
		  AND `+visibilityExpr, seq,
		peerID, peerID, peerID, peerID, peerID, peerID, peerID, peerID).Scan(&n)
	return n > 0, err
}

// AckIfVisible acks one message when it is visible to that peer, reporting
// whether the ack was applied.
func (s *sqliteStore) AckIfVisible(messageSeq int64, peerID string, ts int64) (bool, error) {
	// Serialize the ack insert and watermark advance: a stale target computed
	// concurrently with a newer ack must never move the watermark backwards.
	s.mu.Lock()
	defer s.mu.Unlock()
	ok, err := s.MessageVisibleTo(messageSeq, peerID)
	if err != nil || !ok {
		return false, err
	}
	if err := s.Ack(messageSeq, peerID, ts); err != nil {
		return false, err
	}
	return true, nil
}

// ReadWatermark returns how far peerID has processed in scope. 0 means
// nothing processed yet (also the value when no row exists).
func (s *sqliteStore) ReadWatermark(scope, peerID string) (int64, error) {
	var seq int64
	err := s.db.QueryRow(`SELECT seq FROM peer_read_watermarks WHERE scope=? AND peer_id=?`,
		scope, peerID).Scan(&seq)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return seq, err
}

// AdvanceReadWatermark moves one (scope, peer) watermark forward as far as
// the ack set allows. A visible pending-approval message is a hole and pins
// it; messages outside the peer's visibility (join boundaries, private
// replies to someone else) are skipped rather than allowed to block the
// scope forever. Rejected messages are terminal and skipped.
//
// The target is recomputed from the ack rows rather than incremented: acks
// arrive out of seq order (batch drains, retries), so the watermark must be a
// function of the ack set, not of arrival order.
func (s *sqliteStore) AdvanceReadWatermark(scope, peerID string, ts int64) (int64, error) {
	if scope == "" || scope == "-" {
		return 0, nil
	}
	// Oldest message in this scope that is visible to the peer and still
	// unacked. Pending approval is deliberately not excluded: it is a hole
	// that must pin the watermark until a human resolves it (DESIGN §5.4).
	// Rejected messages are terminal and never deliverable, so they are
	// skipped rather than allowed to block the scope forever.
	var head sql.NullInt64
	err := s.db.QueryRow(`SELECT MIN(m.seq) FROM messages m
		WHERE m.scope = ?
		  AND m.delivery_gate = ''
		  AND m.approval_state != 'rejected'
		  AND NOT EXISTS (SELECT 1 FROM acks a WHERE a.message_seq = m.seq AND a.peer_id = ?)
		  AND `+visibilityExpr,
		scope, peerID,
		peerID, peerID, peerID, peerID, peerID, peerID, peerID, peerID,
	).Scan(&head)
	if err != nil {
		return 0, err
	}

	cur, err := s.ReadWatermark(scope, peerID)
	if err != nil {
		return 0, err
	}

	// Target: newest visible seq strictly below the hole. With no hole, the
	// peer has acked everything visible, so the newest visible seq wins.
	var target int64
	if head.Valid {
		err = s.db.QueryRow(`SELECT COALESCE(MAX(m.seq),0) FROM messages m
			WHERE m.scope = ? AND m.seq < ?
			  AND m.delivery_gate = ''
			  AND m.approval_state != 'rejected'
			  AND `+visibilityExpr,
			scope, head.Int64,
			peerID, peerID, peerID, peerID, peerID, peerID, peerID, peerID,
		).Scan(&target)
	} else {
		err = s.db.QueryRow(`SELECT COALESCE(MAX(m.seq),0) FROM messages m
			WHERE m.scope = ?
			  AND m.delivery_gate = ''
			  AND m.approval_state != 'rejected'
			  AND `+visibilityExpr,
			scope,
			peerID, peerID, peerID, peerID, peerID, peerID, peerID, peerID,
		).Scan(&target)
	}
	if err != nil {
		return 0, err
	}
	if target <= cur {
		return cur, nil
	}
	if _, err := s.db.Exec(`INSERT INTO peer_read_watermarks(scope,peer_id,seq,updated_at) VALUES(?,?,?,?)
		ON CONFLICT(scope,peer_id) DO UPDATE SET
		  seq=MAX(peer_read_watermarks.seq, excluded.seq),
		  updated_at=excluded.updated_at`,
		scope, peerID, target, ts); err != nil {
		return 0, err
	}
	return target, nil
}

// scopeHeadSelect yields, per scope, only the oldest visible unacked message
// above the peer's read watermark. FIFO is therefore a property of the
// delivery query, not of any client. Acks remain an idempotency guard so a
// batch redelivery cannot surface a message the worker already confirmed.
// A pending-approval message is not deliverable, but it is a barrier: later
// messages in the same scope wait until the human resolves it.
var scopeHeadSelect = `SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,
	requires_approval,approval_state,payload,created_at,
	status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint FROM (
	SELECT m.seq,m.id,m.sender,m.recipient,m.kind,m.in_reply_to,m.root_id,
	 m.requires_approval,m.approval_state,m.payload,m.created_at,
	 m.status,m.op,m.target,m.detail,m.decision,m.expires_at,
	 m.run_id,m.parent_task_id,m.depends_on_json,m.assignment_id,m.fence_epoch,m.delivery_gate,m.workspace_hint,
	 ROW_NUMBER() OVER (PARTITION BY m.scope ORDER BY m.seq) rn
	FROM messages m
	WHERE m.scope != '' AND m.scope != '-'
	  AND m.delivery_gate = ''
	  AND m.approval_state NOT IN ('pending','rejected')
	  AND m.seq > COALESCE((SELECT w.seq FROM peer_read_watermarks w
	       WHERE w.scope = m.scope AND w.peer_id = ?), 0)
	  AND NOT EXISTS (SELECT 1 FROM acks a WHERE a.message_seq = m.seq AND a.peer_id = ?)
	  AND ` + visibilityExpr + `
	  AND NOT EXISTS (
	    SELECT 1 FROM messages p
	    WHERE p.scope = m.scope AND p.seq < m.seq
	      AND p.delivery_gate = ''
	      AND p.approval_state = 'pending'
	      AND ` + visibilityExprFor("p") + `
	  )
) WHERE rn = 1 ORDER BY seq ASC LIMIT ?`

func (s *sqliteStore) ScopeHead(peerID string, limit int) ([]*Message, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.Query(scopeHeadSelect, peerID, peerID,
		peerID, peerID, peerID, peerID, peerID, peerID, peerID, peerID,
		peerID, peerID, peerID, peerID, peerID, peerID, peerID, peerID,
		limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ReadStat is one message's read count and its eligible audience size, both
// computed server-side so the console never re-derives eligibility.
type ReadStat struct {
	Read  int
	Total int
}

// readEligiblePeerExprFor is the per-message audience predicate for a
// candidate reader column. It deliberately mirrors visibilityExpr at the
// message level instead of inferring the audience from the scope: one thread
// can contain broadcast, room-wide, and one-to-one messages.
func readEligiblePeerExprFor(peer string) string {
	return fmt.Sprintf(`(
  (m.recipient LIKE 'grp\_%%' ESCAPE '\' AND EXISTS (
    SELECT 1 FROM room_members rm
    WHERE rm.room_id = m.recipient AND rm.peer_id = %[1]s
      AND rm.start_seq < m.seq))
  OR (m.recipient NOT LIKE 'grp\_%%' ESCAPE '\' AND m.recipient != '*'
      AND m.recipient NOT IN ('operator','system','')
      AND %[1]s = m.recipient)
  OR (m.recipient = '*')
  OR (m.sender != %[1]s AND m.root_id != '' AND EXISTS (
    SELECT 1 FROM ticket_subscriptions ts
    JOIN tickets t ON t.id = ts.ticket_id
    WHERE ts.thread_root = m.root_id AND t.assignee = %[1]s
      AND t.state = 'open' AND ts.mode IN ('own','context')
      AND EXISTS (
        SELECT 1 FROM messages pm
        WHERE pm.root_id = m.root_id
          AND (pm.sender = %[1]s OR pm.recipient = %[1]s))))
)`, peer)
}

var readEligiblePeerExpr = readEligiblePeerExprFor("w.peer_id")

func (s *sqliteStore) ReadStats(seqs []int64) (map[int64]ReadStat, error) {
	out := map[int64]ReadStat{}
	if len(seqs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(seqs))
	for _, seq := range seqs {
		args = append(args, seq)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(seqs)), ",")
	rows, err := s.db.Query(`SELECT m.seq, COUNT(DISTINCT w.peer_id) FROM messages m
		JOIN peer_read_watermarks w ON w.scope = m.scope
		 AND w.peer_id != m.sender AND w.seq >= m.seq
		WHERE m.seq IN (`+placeholders+`)
		  AND m.scope NOT IN ('','-')
		  AND m.approval_state NOT IN ('pending','rejected')
		  AND `+readEligiblePeerExpr+`
		GROUP BY m.seq`, args...)
	if err != nil {
		return nil, err
	}
	read, err := func() (map[int64]int, error) {
		res := map[int64]int{}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			var n int
			if err := rows.Scan(&seq, &n); err != nil {
				return nil, err
			}
			res[seq] = n
		}
		return res, rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	trows, err := s.db.Query(`SELECT m.seq,
		  CASE
		    WHEN m.recipient LIKE 'grp\_%' ESCAPE '\' THEN
		      (SELECT COUNT(*) FROM room_members rm
		       WHERE rm.room_id = m.recipient AND rm.start_seq < m.seq
		         AND rm.peer_id != m.sender)
		    WHEN m.recipient = '*' THEN
		      (SELECT COUNT(*) FROM peers p WHERE p.id != m.sender)
		    WHEN m.recipient IN ('operator','system','') THEN 0
		    ELSE
		      (CASE WHEN m.recipient != m.sender THEN 1 ELSE 0 END)
		      + (SELECT COUNT(DISTINCT t.assignee)
		         FROM ticket_subscriptions ts
		         JOIN tickets t ON t.id = ts.ticket_id
		         WHERE m.root_id != '' AND ts.thread_root = m.root_id
		           AND t.state = 'open' AND ts.mode IN ('own','context')
		           AND t.assignee != m.sender AND t.assignee != m.recipient)
		  END
		FROM messages m
		WHERE m.seq IN (`+placeholders+`)
		  AND m.scope NOT IN ('','-')
		  AND m.approval_state NOT IN ('pending','rejected')`, args...)
	if err != nil {
		return nil, err
	}
	defer trows.Close()
	for trows.Next() {
		var seq int64
		var total int
		if err := trows.Scan(&seq, &total); err != nil {
			return nil, err
		}
		out[seq] = ReadStat{Read: read[seq], Total: total}
	}
	return out, trows.Err()
}

// ReadPeers returns who has read each message, derived from the same
// watermarks ReadStats counts. The console's "who has picked this up"
// popover needs the identities, not just the number.
func (s *sqliteStore) ReadPeers(seqs []int64) (map[int64][]string, error) {
	out := map[int64][]string{}
	if len(seqs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(seqs))
	for _, seq := range seqs {
		args = append(args, seq)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(seqs)), ",")
	rows, err := s.db.Query(`SELECT DISTINCT m.seq, w.peer_id FROM messages m
		JOIN peer_read_watermarks w ON w.scope = m.scope
		 AND w.peer_id != m.sender AND w.seq >= m.seq
		WHERE m.seq IN (`+placeholders+`)
		  AND m.scope NOT IN ('','-')
		  AND m.approval_state NOT IN ('pending','rejected')
		  AND `+readEligiblePeerExpr+`
		ORDER BY m.seq, w.peer_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var peer string
		if err := rows.Scan(&seq, &peer); err != nil {
			return nil, err
		}
		out[seq] = append(out[seq], peer)
	}
	return out, rows.Err()
}

func (s *sqliteStore) ThreadMessages(rootID string, limit int) ([]*Message, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 10000 {
		limit = 10000
	}
	rows, err := s.db.Query(`SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,
		status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint
		FROM messages WHERE root_id=? ORDER BY seq ASC LIMIT ?`, rootID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// LastNInThread returns the newest n messages of one thread, oldest-first.
func (s *sqliteStore) LastNInThread(rootID string, n int) ([]*Message, error) {
	rows, err := s.db.Query(`SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,
		status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint
		FROM messages WHERE root_id=? ORDER BY seq DESC LIMIT ?`, rootID, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rev []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		rev = append(rev, m)
	}
	// reverse to chronological
	out := make([]*Message, len(rev))
	for i, m := range rev {
		out[len(rev)-1-i] = m
	}
	return out, rows.Err()
}

// ThreadPage implements cursor pagination for one thread. See the Store
// interface for the direction of HasMore in each mode.
const (
	defaultThreadPageSize = 50
	maxThreadPageSize     = 200
)

func (s *sqliteStore) ThreadPage(rootID string, beforeSeq, afterSeq int64, limit int) (*ThreadPage, error) {
	if limit <= 0 {
		limit = defaultThreadPageSize
	}
	if limit > maxThreadPageSize {
		limit = maxThreadPageSize
	}
	// Fetch one extra row to answer HasMore without a second query.
	const cols = `SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,
		status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint
		FROM messages WHERE root_id=?`
	var (
		rows       *sql.Rows
		err        error
		descending bool
	)
	switch {
	case afterSeq > 0:
		// Polling: walk forward from the client's cursor.
		rows, err = s.db.Query(cols+` AND seq>? ORDER BY seq ASC LIMIT ?`, rootID, afterSeq, limit+1)
	case beforeSeq > 0:
		// Older page: newest rows below the cursor, then reverse.
		rows, err = s.db.Query(cols+` AND seq<? ORDER BY seq DESC LIMIT ?`, rootID, beforeSeq, limit+1)
		descending = true
	default:
		// Newest page, the default the console opens on.
		rows, err = s.db.Query(cols+` ORDER BY seq DESC LIMIT ?`, rootID, limit+1)
		descending = true
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]*Message, 0, limit+1)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	page := &ThreadPage{HasMore: len(msgs) > limit}
	if page.HasMore {
		msgs = msgs[:limit]
	}
	if descending {
		out := make([]*Message, len(msgs))
		for i, m := range msgs {
			out[len(msgs)-1-i] = m
		}
		msgs = out
	}
	page.Messages = msgs

	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE root_id=?`, rootID).Scan(&page.Total); err != nil {
		return nil, err
	}
	return page, nil
}

// LastNVisibleInThread returns the newest n messages of one thread that peerID
// may read, oldest-first: the shared visibility rule (§4.4) plus the peer's own
// messages. This backs the room read-back (GET /messages/room): the pull API is
// a delivery queue and drops what the peer already acked, so without it a
// member cannot see what the others just said before it speaks. Private replies
// that live in the same thread stay hidden from everyone but their addressee.
func (s *sqliteStore) LastNVisibleInThread(rootID, peerID string, n int) ([]*Message, error) {
	return s.LastNVisibleInThreadFiltered(rootID, peerID, n, true)
}

func (s *sqliteStore) LastNVisibleInThreadFiltered(rootID, peerID string, n int, includeStatus bool) ([]*Message, error) {
	if n <= 0 || n > 200 {
		n = 20
	}
	statusFilter := ""
	if !includeStatus {
		statusFilter = " AND m.kind != 'status'"
	}
	rows, err := s.db.Query(visibleSelect+`
		WHERE m.root_id = ?`+statusFilter+`
		  AND m.delivery_gate = ''
		  AND m.approval_state NOT IN ('pending','rejected')
		  AND (m.sender = ? OR `+visibilityExpr+`)
		ORDER BY m.seq DESC LIMIT ?`,
		rootID, peerID,
		peerID, peerID, peerID, peerID, peerID, peerID, peerID, peerID,
		n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rev []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		rev = append(rev, m)
	}
	out := make([]*Message, len(rev))
	for i, m := range rev {
		out[len(rev)-1-i] = m
	}
	return out, rows.Err()
}

func (s *sqliteStore) PeerDMPage(peerID string, beforeSeq, afterSeq int64, limit int, hideStatus bool) (*ThreadPage, error) {
	if limit <= 0 {
		limit = defaultThreadPageSize
	}
	if limit > maxThreadPageSize {
		limit = maxThreadPageSize
	}
	exact := "op/" + peerID
	prefix := "op/" + likeEscape(peerID) + "/%"
	where := `(root_id = ? OR root_id LIKE ? ESCAPE '\')`
	if hideStatus {
		where += ` AND kind != 'status'`
	}
	cols := `SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,
		status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint
		FROM messages WHERE ` + where
	var (
		rows       *sql.Rows
		err        error
		descending bool
	)
	switch {
	case afterSeq > 0:
		rows, err = s.db.Query(cols+` AND seq>? ORDER BY seq ASC LIMIT ?`, exact, prefix, afterSeq, limit+1)
	case beforeSeq > 0:
		rows, err = s.db.Query(cols+` AND seq<? ORDER BY seq DESC LIMIT ?`, exact, prefix, beforeSeq, limit+1)
		descending = true
	default:
		rows, err = s.db.Query(cols+` ORDER BY seq DESC LIMIT ?`, exact, prefix, limit+1)
		descending = true
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]*Message, 0, limit+1)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page := &ThreadPage{HasMore: len(msgs) > limit}
	if page.HasMore {
		msgs = msgs[:limit]
	}
	if descending {
		out := make([]*Message, len(msgs))
		for i, m := range msgs {
			out[len(msgs)-1-i] = m
		}
		msgs = out
	}
	page.Messages = msgs
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE `+where, exact, prefix).Scan(&page.Total); err != nil {
		return nil, err
	}
	return page, nil
}

func (s *sqliteStore) CountThreadSince(rootID string, sinceSeq int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE root_id=? AND seq>? AND kind!='status'`, rootID, sinceSeq).Scan(&n)
	return n, err
}

func (s *sqliteStore) LastTaskHandshakeTs(sender, inReplyTo, status string) (int64, error) {
	var v sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(created_at) FROM messages
		WHERE sender=? AND in_reply_to=? AND kind='status' AND status=?`, sender, inReplyTo, status).Scan(&v)
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return v.Int64, nil
}

func (s *sqliteStore) CountTaskStatus(rootID, sender, inReplyTo, status string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages
		WHERE root_id=? AND sender=? AND in_reply_to=? AND kind='status' AND status=?`,
		rootID, sender, inReplyTo, status).Scan(&n)
	return n, err
}

func (s *sqliteStore) HasTaskTerminal(sender, inReplyTo string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages
		WHERE sender=? AND in_reply_to=? AND (kind='result' OR (kind='status' AND status IN ('cancelled','dropped')))`,
		sender, inReplyTo).Scan(&n)
	return n > 0, err
}

func (s *sqliteStore) ListStalledDirectTasks(olderThan, newerThan int64, limit int) ([]*Message, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.db.Query(visibleSelect+`
		WHERE m.kind = 'task'
		  AND m.delivery_gate = ''
		  AND m.recipient NOT IN ('*', 'operator', 'system', '')
		  AND m.recipient NOT LIKE 'grp\_%' ESCAPE '\'
		  AND m.approval_state NOT IN ('pending', 'rejected')
		  AND m.created_at <= ? AND m.created_at >= ?
		  AND NOT EXISTS (
		    SELECT 1 FROM acks a
		    WHERE a.message_seq = m.seq AND a.peer_id = m.recipient
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM messages r
		    WHERE r.in_reply_to = m.id
		      AND r.sender = m.recipient
		      AND (r.kind = 'result' OR (r.kind = 'status' AND r.status IN ('cancelled','dropped','progress','blocked','ready')))
		  )
		ORDER BY m.seq ASC LIMIT ?`, olderThan, newerThan, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *sqliteStore) ThreadOldestTs(rootID string) (int64, error) {
	var ts sql.NullInt64
	err := s.db.QueryRow(`SELECT MIN(created_at) FROM messages WHERE root_id=?`, rootID).Scan(&ts)
	if err != nil {
		return 0, err
	}
	if !ts.Valid {
		return 0, nil
	}
	return ts.Int64, nil
}

func (s *sqliteStore) MaxSeq() (int64, error) {
	var v sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(seq) FROM messages`).Scan(&v)
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return v.Int64, nil
}

func (s *sqliteStore) ThreadRootsAfter(after string, limit int) ([]string, error) {
	query := `SELECT DISTINCT root_id FROM messages WHERE root_id > ? ORDER BY root_id LIMIT ?`
	if after == "" {
		query = `SELECT DISTINCT root_id FROM messages WHERE root_id >= ? ORDER BY root_id LIMIT ?`
	}
	rows, err := s.db.Query(query, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqliteStore) SearchMessages(query string, limit int) ([]*Message, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query)
	rows, err := s.db.Query(`SELECT seq,id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,
		status,op,target,detail,decision,expires_at,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint
		FROM messages WHERE payload LIKE ? ESCAPE '\' ORDER BY seq DESC LIMIT ?`, "%"+esc+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *sqliteStore) ApproveMessage(seq int64, approved bool) error {
	state := "approved"
	if !approved {
		state = "rejected"
	}
	_, err := s.db.Exec(`UPDATE messages SET approval_state=? WHERE seq=?`, state, seq)
	return err
}

func (s *sqliteStore) DeleteMessages(seqs []int64) error {
	if len(seqs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, seq := range seqs {
		if _, err := tx.Exec(`DELETE FROM acks WHERE message_seq=?`, seq); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM message_tickets WHERE message_seq=?`, seq); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE seq=?`, seq); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqliteStore) LastHandshakeTs(rootID, sender, status string) (int64, error) {
	var v sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(created_at) FROM messages
		WHERE root_id=? AND sender=? AND kind='status' AND status=?`, rootID, sender, status).Scan(&v)
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return v.Int64, nil
}

// ---- permission handshake (§6.5) ----

func (s *sqliteStore) CreatePermissionRequest(pr *PermissionRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return insertPermissionRequestRow(s.db, pr)
}

func (s *sqliteStore) GetPermissionRequest(requestID string) (*PermissionRequest, error) {
	var pr PermissionRequest
	err := s.db.QueryRow(`SELECT request_id,thread,requester,approver,status,op,target,detail,created_at,expires_at,decided_at,decision_id
		FROM permission_requests WHERE request_id=?`, requestID).
		Scan(&pr.RequestID, &pr.Thread, &pr.Requester, &pr.Approver, &pr.Status,
			&pr.Op, &pr.Target, &pr.Detail, &pr.CreatedAt, &pr.ExpiresAt, &pr.DecidedAt, &pr.DecisionID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &pr, nil
}

func (s *sqliteStore) CountOpenPermissions(thread string, now int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM permission_requests
		WHERE thread=? AND status='pending' AND expires_at>?`, thread, now).Scan(&n)
	return n, err
}

// DecidePermission inserts the decision message and conditionally flips a
// pending, unexpired row in ONE transaction. won=false must be followed by
// a re-read so the caller can tell same-value idempotency from conflicts.
func (s *sqliteStore) DecidePermission(msg *Message, requestID, decision string, decidedAt int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO messages(id,sender,recipient,kind,in_reply_to,root_id,requires_approval,approval_state,payload,created_at,status,op,target,detail,decision,expires_at,scope,run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, msg.ID, msg.Sender, msg.Recipient, msg.Kind, msg.InReplyTo, msg.RootID,
		boolToInt(msg.RequiresApproval), msg.ApprovalState, msg.Payload, msg.CreatedAt,
		msg.Status, msg.Op, msg.Target, msg.Detail, msg.Decision, msg.ExpiresAt, ScopeKey(msg),
		msg.RunID, msg.ParentTaskID, msg.DependsOnJSON, msg.AssignmentID, msg.FenceEpoch, msg.DeliveryGate, msg.WorkspaceHint); err != nil {
		return false, err
	}
	newStatus := "allowed"
	if decision == "deny" {
		newStatus = "denied"
	}
	res, err := tx.Exec(`UPDATE permission_requests
		SET status=?, decided_at=?, decision_id=?
		WHERE request_id=? AND status='pending' AND expires_at>?`,
		newStatus, decidedAt, msg.ID, requestID, decidedAt)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, tx.Commit()
	}
	return true, tx.Commit()
}

func (s *sqliteStore) MarkPermissionExpired(requestID string, now int64) error {
	_, err := s.db.Exec(`UPDATE permission_requests SET status='expired'
		WHERE request_id=? AND status='pending' AND expires_at<=?`, requestID, now)
	return err
}

func (s *sqliteStore) PrunePermissions(olderThan int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM permission_requests WHERE expires_at<? AND status!='pending'`, olderThan)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---- acks ----

func (s *sqliteStore) Ack(seq int64, peerID string, ts int64) error {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO acks(message_seq,peer_id,acked_at) VALUES(?,?,?)`, seq, peerID, ts); err != nil {
		return err
	}
	// Keep the low-level ack API consistent with AckIfVisible: legacy/direct
	// callers still get the watermark side effect, and the audit row remains
	// idempotent on replay.
	var scope string
	if err := s.db.QueryRow(`SELECT scope FROM messages WHERE seq=?`, seq).Scan(&scope); err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	_, err := s.AdvanceReadWatermark(scope, peerID, ts)
	return err
}

func (s *sqliteStore) IsAcked(seq int64, peerID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM acks WHERE message_seq=? AND peer_id=?`, seq, peerID).Scan(&n)
	return n > 0, err
}

func (s *sqliteStore) AckedCount(seq int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM acks WHERE message_seq=?`, seq).Scan(&n)
	return n, err
}

// ---- fuses ----

func (s *sqliteStore) FuseWatermark(rootID string) (int64, error) {
	var seq sql.NullInt64
	err := s.db.QueryRow(`SELECT cleared_seq FROM thread_fuses WHERE root_id=?`, rootID).Scan(&seq)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}

func (s *sqliteStore) SetFuseWatermark(rootID string, seq int64) error {
	_, err := s.db.Exec(`INSERT INTO thread_fuses(root_id,cleared_seq,updated_at) VALUES(?,?,?)
		ON CONFLICT(root_id) DO UPDATE SET cleared_seq=excluded.cleared_seq, updated_at=excluded.updated_at`,
		rootID, seq, time.Now().Unix())
	return err
}

func (s *sqliteStore) ClearFuseWatermark(rootID string) error {
	_, err := s.db.Exec(`DELETE FROM thread_fuses WHERE root_id=?`, rootID)
	return err
}

// ---- verify ----

func (s *sqliteStore) SetSmoke(peerID, smokeID string, ts int64) error {
	_, err := s.db.Exec(`INSERT INTO verify_state(peer_id,smoke_id,updated_at) VALUES(?,?,?)
		ON CONFLICT(peer_id) DO UPDATE SET smoke_id=excluded.smoke_id, updated_at=excluded.updated_at`, peerID, smokeID, ts)
	return err
}

func (s *sqliteStore) GetSmoke(peerID string) (string, int64, error) {
	var id string
	var ts int64
	err := s.db.QueryRow(`SELECT smoke_id,updated_at FROM verify_state WHERE peer_id=?`, peerID).Scan(&id, &ts)
	if err == sql.ErrNoRows {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	return id, ts, nil
}

func (s *sqliteStore) ClearSmoke(peerID string) error {
	_, err := s.db.Exec(`DELETE FROM verify_state WHERE peer_id=?`, peerID)
	return err
}

// ---- audit ----

func (s *sqliteStore) AppendAudit(actor, action, detail string, ts int64) error {
	_, err := s.db.Exec(`INSERT INTO audit_log(ts,actor,action,detail) VALUES(?,?,?,?)`, ts, actor, action, detail)
	return err
}

func (s *sqliteStore) ListAudit(actor, action string, since, limit int) ([]*AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := `SELECT seq,ts,actor,action,detail FROM audit_log WHERE seq>?`
	args := []any{since}
	if actor != "" {
		q += ` AND actor=?`
		args = append(args, actor)
	}
	if action != "" {
		q += ` AND action=?`
		args = append(args, action)
	}
	q += ` ORDER BY seq ASC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.Seq, &e.Ts, &e.Actor, &e.Action, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

func (s *sqliteStore) PruneAudit(olderThan int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM audit_log WHERE ts<?`, olderThan)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---- ops ----

func (s *sqliteStore) DBSize() (int64, error) {
	var pageCount, pageSize int64
	if err := s.db.QueryRow(`PRAGMA page_count`).Scan(&pageCount); err != nil {
		return 0, err
	}
	if err := s.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, err
	}
	return pageCount * pageSize, nil
}

func (s *sqliteStore) DBWalSize() int64 {
	if s.path == "" || s.path == ":memory:" {
		return 0
	}
	st, err := os.Stat(s.path + "-wal")
	if err != nil {
		return 0
	}
	return st.Size()
}

func (s *sqliteStore) FreelistSize() (int64, error) {
	var freeCount, pageSize int64
	if err := s.db.QueryRow(`PRAGMA freelist_count`).Scan(&freeCount); err != nil {
		return 0, err
	}
	if err := s.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, err
	}
	return freeCount * pageSize, nil
}

func (s *sqliteStore) CheckpointTruncate() error {
	_, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

func (s *sqliteStore) Vacuum() error {
	if _, err := s.db.Exec(`VACUUM`); err != nil {
		return err
	}
	_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return nil
}

func (s *sqliteStore) Close() error { return s.db.Close() }

// SetMessageDeliveryGate flips one message's DAG delivery barrier. It is a
// single-row update used by the projector's per-message paths; the atomic
// ticket-level variant is SetTicketDepsState.
func (s *sqliteStore) SetMessageDeliveryGate(seq int64, gate string) error {
	_, err := s.db.Exec(`UPDATE messages SET delivery_gate=? WHERE seq=?`, gate, seq)
	return err
}
