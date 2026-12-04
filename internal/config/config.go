package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/AlixWang/agent-relay/internal/mcpgateway"
)

// Config mirrors configs/config.toml.example. All durations are seconds
// unless the field name says otherwise.
type Config struct {
	ListenAddr string `toml:"listen_addr"` // "auto" | "tailnet" | explicit IP
	Port       int    `toml:"port"`
	DataDir    string `toml:"data_dir"`
	Public     bool   `toml:"public"`
	TLSCert    string `toml:"tls_cert"`
	TLSKey     string `toml:"tls_key"`

	// BehindProxy declares that TLS terminates at a reverse proxy
	// (caddy/nginx/traefik) in front of this server. Effects:
	//   - PublicAddr is advertised to assistants (onboarding prompts)
	//     instead of the bind address;
	//   - admin cookies get Secure (the outside is HTTPS even though the
	//     local hop is plain HTTP);
	//   - client IPs are read from X-Forwarded-For (RemoteAddr would
	//     always be the proxy otherwise, poisoning audit/token last_ip).
	// The proxy itself is configured out-of-band (install.sh writes the
	// caddy site file; see docs/DEPLOY.md for nginx equivalents).
	// Requires Public=false (double TLS is a misconfiguration).
	BehindProxy  bool   `toml:"behind_proxy"`
	PublicAddr   string `toml:"public_addr"`   // e.g. https://relay.example.com
	TrustedProxy string `toml:"trusted_proxy"` // CIDR allowed to set X-Forwarded-For, default 127.0.0.1/32

	AdminPasswordHash string `toml:"admin_password_hash"`

	Protocol  int `toml:"protocol"`
	MinClient int `toml:"min_client"`

	OnlineTimeoutSecs int `toml:"online_timeout_secs"`
	VerifyTimeoutSecs int `toml:"verify_timeout_secs"`
	FuseMaxMessages   int `toml:"fuse_max_messages"`
	FuseMaxAgeSecs    int `toml:"fuse_max_age_secs"`
	RatePerMinute     int `toml:"rate_per_minute"`
	// Deterministic task admission (docs/SUPERAGENT.md Phase 3). Defaults
	// preserve the historical behaviour: peers may delegate tasks, and a
	// peer-created task is not automatically held for the operator.
	AllowPeerTasks               bool `toml:"allow_peer_tasks"`
	RequireTaskApprovalFromPeers bool `toml:"require_task_approval_from_peers"`
	// Permission handshake (§6.5): per-thread caps for execution-time
	// remote approval. Zero disables the corresponding cap.
	MaxOpenPermissions   int   `toml:"max_open_permissions"`
	ProgressThrottleSecs int64 `toml:"progress_throttle_secs"`
	PermissionTTLSecs    int64 `toml:"permission_ttl_secs"`
	MessageTTLDays       int   `toml:"message_ttl_days"`
	PeerPruneAfterDays   int   `toml:"peer_prune_after_days"`
	AuditRetentionDays   int   `toml:"audit_retention_days"`
	// Agent runtime diagnostics (DESIGN §4.11): short-lived operational logs
	// uploaded by clients, separate from the audit trail.
	AgentLogRetentionDays  int `toml:"agent_log_retention_days"`
	AgentLogRatePerMinute  int `toml:"agent_log_rate_per_minute"`
	AgentLogMaxRowsPerPeer int `toml:"agent_log_max_rows_per_peer"`

	OfflineWebhookURL string `toml:"offline_webhook_url"`
	MaxBodyBytes      int    `toml:"max_body_bytes"`

	// Self-service resource registration (DESIGN §4.12, ADR 0006).
	ResourceSelfRegistration bool `toml:"resource_self_registration"`
	ResourcePendingMax       int  `toml:"resource_pending_max_per_peer"`
	ResourceLiveMax          int  `toml:"resource_live_max_per_peer"`
	ResourceSubmitPerHour    int  `toml:"resource_submit_per_hour"`
	ResourcePendingTTLDays   int  `toml:"resource_pending_ttl_days"`
	ResourceNotifyBatchSecs  int  `toml:"resource_notify_batch_secs"`

	// Watch-layer script self-update (DESIGN §8.9b). On by default: a peer
	// whose reported script_version differs from the server's embedded
	// artifact gets a `script_update` event in its heartbeat response. Off is
	// the operator kill-switch; peers still report and are still displayed.
	ScriptsUpdateEnabled bool `toml:"scripts_update_enabled"`

	// SSE push (DESIGN §4.4b): outbound-only event stream assistants can
	// hold instead of short-polling. Zero disables the corresponding knob.
	StreamKeepaliveSecs int `toml:"stream_keepalive_secs"`
	StreamMaxPerPeer    int `toml:"stream_max_per_peer"`
	// StreamWriteTimeoutSecs bounds one SSE frame write (ADR-0008). A stuck
	// TCP peer would otherwise hold a handler forever; the deadline turns it
	// into a counted write timeout. 0 disables the deadline (old behaviour).
	StreamWriteTimeoutSecs int `toml:"stream_write_timeout_secs"`
	// Pre-auth admission budget (ADR-0008): per source IP, how many
	// register/login/bearer-authentication requests may be in flight, and
	// how many authentication failures per rolling minute are tolerated.
	// 0 disables the corresponding limit.
	MaxPreAuthPerIP       int `toml:"max_pre_auth_per_ip"`
	MaxPreAuthFailsPerMin int `toml:"max_pre_auth_fails_per_min"`

	// Phase 2/3 orchestration bounds (ADR-0009). All values are positive
	// hard caps; guard.Limits keeps zero = unlimited for hand-built tests.
	MaxDelegationDepth  int `toml:"max_delegation_depth"`
	MaxDispatchFailures int `toml:"max_dispatch_failures"`
	MaxDAGNodes         int `toml:"max_dag_nodes"`
	MaxDAGEdges         int `toml:"max_dag_edges"`

	// Assistant profile (§8.7): self-reported capabilities + usual tasks.
	// The server nudges online peers to refresh via heartbeat when the
	// profile is older than this. 0 disables the nudge.
	ProfileRefreshDays int `toml:"profile_refresh_days"`

	// Rooms (§6.8): group chat rides the normal message path — a room is a
	// routing alias with a member list, not a peer. These bound the blast
	// radius: member cap, and a time-windowed message cap per room thread
	// (rooms are long-lived, so the whole-thread fuse would wedge them).
	MaxRoomMembers      int `toml:"max_room_members"`
	RoomFuseMaxMessages int `toml:"room_fuse_max_messages"`
	RoomFuseWindowSecs  int `toml:"room_fuse_window_secs"`

	// Muse account authorization + keepalive (DESIGN §4.9). Optional: with
	// no authorized accounts the loop performs no network calls. A zero
	// keepalive interval disables the background loop (manual actions still
	// work); a zero wake cooldown means the default 300s.
	MuseKeepaliveSecs    int    `toml:"muse_keepalive_secs"`
	MuseWakeCooldownSecs int    `toml:"muse_wake_cooldown_secs"`
	MuseHTTPTimeoutSecs  int    `toml:"muse_http_timeout_secs"`
	MuseAutoWake         bool   `toml:"muse_auto_wake"`
	MuseBaseURL          string `toml:"muse_base_url"`
	MuseProxyURL         string `toml:"muse_proxy_url"`

	// Direct Muse agent chat (DESIGN §3–§5). The deploy gate defaults off;
	// runtime and per-member consent are separate layers. The remaining
	// values mirror D7/D8/D9/D25 and bound the feature even after the deploy
	// flag is turned on.
	MuseDirectChatEnabled     bool `toml:"muse_direct_chat_enabled"`
	MuseChatMaxConcurrent     int  `toml:"muse_chat_max_concurrent"`
	MuseChatDefaultBudgetSecs int  `toml:"muse_chat_default_budget_secs"`
	MuseChatMaxBudgetSecs     int  `toml:"muse_chat_max_budget_secs"`
	MuseChatPollSecs          int  `toml:"muse_chat_poll_secs"`
	MuseChatPerPeerPerMinute  int  `toml:"muse_chat_per_peer_per_minute"`
	MuseChatPerPeerPerHour    int  `toml:"muse_chat_per_peer_per_hour"`
	MuseChatGlobalPerMinute   int  `toml:"muse_chat_global_per_minute"`
	// MuseApprovalOrphanNotify controls the one-shot
	// muse.chat.approval_orphaned row written when a job reaches a terminal
	// state with a last-observed pending approval. The timeout audit is always
	// written; this only turns the extra intervention warning off.
	MuseApprovalOrphanNotify bool `toml:"muse_approval_orphan_notify"`

	// Tiered Muse task nudge (warm-wake via direct-chat when a 1:1 task sits
	// un-started/un-acked past muse_task_nudge_after_secs). Still gated by
	// muse_direct_chat_enabled, runtime switch, and per-account chat_enabled.
	MuseTaskNudgeEnabled      bool `toml:"muse_task_nudge_enabled"`
	MuseTaskNudgeAfterSecs    int  `toml:"muse_task_nudge_after_secs"`
	MuseTaskNudgeCooldownSecs int  `toml:"muse_task_nudge_cooldown_secs"`
	// Relay MCP gateway v5. Service segments live under
	// [mcp_gateway.services.<id>]; writes are off by default and credentials
	// are secret:<name> references only.
	MCPGateway mcpgateway.Config `toml:"mcp_gateway"`
}

// Default returns the documented defaults (DESIGN §6.1, §10.2).
func Default() *Config {
	return &Config{
		ListenAddr:                   "auto",
		Port:                         18789,
		DataDir:                      "/var/lib/agent-relay",
		Public:                       false,
		Protocol:                     1,
		MinClient:                    1,
		OnlineTimeoutSecs:            300,
		VerifyTimeoutSecs:            600,
		FuseMaxMessages:              500,
		FuseMaxAgeSecs:               24 * 3600,
		RatePerMinute:                60,
		AllowPeerTasks:               true,
		RequireTaskApprovalFromPeers: false,
		MaxOpenPermissions:           10,
		ProgressThrottleSecs:         10,
		PermissionTTLSecs:            600,
		MessageTTLDays:               30,
		PeerPruneAfterDays:           7,
		AuditRetentionDays:           30,
		AgentLogRetentionDays:        7,
		AgentLogRatePerMinute:        60,
		AgentLogMaxRowsPerPeer:       2000,
		MaxBodyBytes:                 1 << 20,
		ResourceSelfRegistration:     true,
		ResourcePendingMax:           20,
		ResourceLiveMax:              100,
		ResourceSubmitPerHour:        10,
		ResourcePendingTTLDays:       30,
		ResourceNotifyBatchSecs:      600,
		ScriptsUpdateEnabled:         true,
		StreamKeepaliveSecs:          20,
		StreamMaxPerPeer:             3,
		StreamWriteTimeoutSecs:       10,
		MaxPreAuthPerIP:              16,
		MaxPreAuthFailsPerMin:        30,
		MaxDelegationDepth:           4,
		MaxDispatchFailures:          3,
		MaxDAGNodes:                  100,
		MaxDAGEdges:                  200,
		ProfileRefreshDays:           7,
		MaxRoomMembers:               16,
		RoomFuseMaxMessages:          60,
		RoomFuseWindowSecs:           3600,
		MuseKeepaliveSecs:            900,
		MuseWakeCooldownSecs:         300,
		MuseHTTPTimeoutSecs:          12,
		MuseAutoWake:                 true,
		MuseBaseURL:                  "https://muse.ai",
		MuseDirectChatEnabled:        false,
		MuseChatMaxConcurrent:        4,
		MuseChatDefaultBudgetSecs:    180,
		MuseChatMaxBudgetSecs:        300,
		MuseChatPollSecs:             2,
		MuseChatPerPeerPerMinute:     6,
		MuseChatPerPeerPerHour:       30,
		MuseChatGlobalPerMinute:      30,
		MuseApprovalOrphanNotify:     true,
		MuseTaskNudgeEnabled:         true,
		MuseTaskNudgeAfterSecs:       180,
		MuseTaskNudgeCooldownSecs:    600,
		MCPGateway:                   mcpgateway.DefaultConfig(),
	}
}

// Load reads a TOML file over the defaults. Unknown keys are rejected so
// typos fail fast instead of silently running with defaults.
func Load(path string) (*Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	known := map[string]bool{
		"listen_addr": true, "port": true, "data_dir": true,
		"public": true, "tls_cert": true, "tls_key": true,
		"behind_proxy": true, "public_addr": true, "trusted_proxy": true,
		"admin_password_hash": true, "protocol": true, "min_client": true,
		"online_timeout_secs": true, "verify_timeout_secs": true,
		"fuse_max_messages": true, "fuse_max_age_secs": true,
		"rate_per_minute": true, "allow_peer_tasks": true,
		"require_task_approval_from_peers": true, "max_open_permissions": true,
		"progress_throttle_secs": true, "permission_ttl_secs": true, "message_ttl_days": true,
		"peer_prune_after_days": true, "audit_retention_days": true,
		"agent_log_retention_days": true, "agent_log_rate_per_minute": true, "agent_log_max_rows_per_peer": true,
		"offline_webhook_url": true, "max_body_bytes": true,
		"resource_self_registration": true, "resource_pending_max_per_peer": true,
		"resource_live_max_per_peer": true, "resource_submit_per_hour": true,
		"resource_pending_ttl_days": true, "resource_notify_batch_secs": true,
		"scripts_update_enabled": true,
		"stream_keepalive_secs":  true, "stream_max_per_peer": true,
		"stream_write_timeout_secs": true,
		"max_pre_auth_per_ip":       true, "max_pre_auth_fails_per_min": true,
		"max_delegation_depth": true, "max_dispatch_failures": true,
		"max_dag_nodes": true, "max_dag_edges": true,
		"profile_refresh_days": true,
		"max_room_members":     true, "room_fuse_max_messages": true,
		"room_fuse_window_secs": true,
		"muse_keepalive_secs":   true, "muse_wake_cooldown_secs": true,
		"muse_http_timeout_secs": true, "muse_auto_wake": true,
		"muse_base_url": true, "muse_proxy_url": true,
		"muse_direct_chat_enabled": true, "muse_chat_max_concurrent": true,
		"muse_chat_default_budget_secs": true, "muse_chat_max_budget_secs": true,
		"muse_chat_poll_secs": true, "muse_chat_per_peer_per_minute": true,
		"muse_chat_per_peer_per_hour": true, "muse_chat_global_per_minute": true,
		"muse_approval_orphan_notify": true,
		"muse_task_nudge_enabled":     true, "muse_task_nudge_after_secs": true,
		"muse_task_nudge_cooldown_secs": true,
		"mcp_gateway":                   true,
	}
	for k := range raw {
		if !known[k] {
			return nil, fmt.Errorf("unknown config key %q in %s", k, path)
		}
	}
	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("decode config %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate enforces the safety invariants (DESIGN §7.3, §10.1).
func (c *Config) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("port %d out of range", c.Port)
	}
	if c.Public && (c.TLSCert == "" || c.TLSKey == "") {
		return fmt.Errorf("public mode requires tls_cert and tls_key")
	}
	if c.BehindProxy {
		if c.Public {
			return fmt.Errorf("behind_proxy and public are mutually exclusive (TLS would terminate twice)")
		}
		if c.PublicAddr == "" {
			return fmt.Errorf("behind_proxy requires public_addr (e.g. https://relay.example.com)")
		}
		if !strings.HasPrefix(c.PublicAddr, "https://") {
			return fmt.Errorf("public_addr must start with https://")
		}
		if _, _, err := net.ParseCIDR(orCIDR(c.TrustedProxy)); err != nil {
			return fmt.Errorf("bad trusted_proxy CIDR: %w", err)
		}
	}
	if c.FuseMaxMessages < 2 {
		return fmt.Errorf("fuse_max_messages must be >= 2")
	}
	if c.RatePerMinute < 1 {
		return fmt.Errorf("rate_per_minute must be >= 1")
	}
	if c.MessageTTLDays < 0 {
		return fmt.Errorf("message_ttl_days must be >= 0")
	}
	if c.PeerPruneAfterDays < 0 {
		return fmt.Errorf("peer_prune_after_days must be >= 0")
	}
	if c.AuditRetentionDays < 0 {
		return fmt.Errorf("audit_retention_days must be >= 0")
	}
	if c.AgentLogRetentionDays < 0 {
		return fmt.Errorf("agent_log_retention_days must be >= 0")
	}
	if c.AgentLogRatePerMinute < 1 {
		return fmt.Errorf("agent_log_rate_per_minute must be >= 1")
	}
	if c.AgentLogMaxRowsPerPeer < 0 {
		return fmt.Errorf("agent_log_max_rows_per_peer must be >= 0")
	}
	if c.ResourcePendingMax < 1 {
		return fmt.Errorf("resource_pending_max_per_peer must be >= 1")
	}
	if c.ResourceLiveMax < 1 {
		return fmt.Errorf("resource_live_max_per_peer must be >= 1")
	}
	if c.ResourceSubmitPerHour < 1 {
		return fmt.Errorf("resource_submit_per_hour must be >= 1")
	}
	if c.ResourcePendingTTLDays < 0 {
		return fmt.Errorf("resource_pending_ttl_days must be >= 0")
	}
	if c.ResourceNotifyBatchSecs < 0 {
		return fmt.Errorf("resource_notify_batch_secs must be >= 0")
	}
	if c.MaxOpenPermissions < 0 {
		return fmt.Errorf("max_open_permissions must be >= 0")
	}
	if c.ProgressThrottleSecs < 0 {
		return fmt.Errorf("progress_throttle_secs must be >= 0")
	}
	if c.PermissionTTLSecs < 0 {
		return fmt.Errorf("permission_ttl_secs must be >= 0")
	}
	if c.StreamKeepaliveSecs < 0 || c.StreamKeepaliveSecs > 120 {
		return fmt.Errorf("stream_keepalive_secs must be 0-120")
	}
	if c.StreamMaxPerPeer < 0 {
		return fmt.Errorf("stream_max_per_peer must be >= 0")
	}
	if c.StreamWriteTimeoutSecs < 0 || c.StreamWriteTimeoutSecs > 120 {
		return fmt.Errorf("stream_write_timeout_secs must be 0-120")
	}
	if c.MaxPreAuthPerIP < 0 {
		return fmt.Errorf("max_pre_auth_per_ip must be >= 0")
	}
	if c.MaxPreAuthFailsPerMin < 0 {
		return fmt.Errorf("max_pre_auth_fails_per_min must be >= 0")
	}
	if c.MaxDelegationDepth < 1 || c.MaxDelegationDepth > 32 {
		return fmt.Errorf("max_delegation_depth must be 1-32")
	}
	if c.MaxDispatchFailures < 1 || c.MaxDispatchFailures > 20 {
		return fmt.Errorf("max_dispatch_failures must be 1-20")
	}
	if c.MaxDAGNodes < 1 || c.MaxDAGNodes > 1000 {
		return fmt.Errorf("max_dag_nodes must be 1-1000")
	}
	if c.MaxDAGEdges < 1 || c.MaxDAGEdges > 5000 {
		return fmt.Errorf("max_dag_edges must be 1-5000")
	}
	if c.ProfileRefreshDays < 0 {
		return fmt.Errorf("profile_refresh_days must be >= 0")
	}
	if c.MaxRoomMembers < 2 || c.MaxRoomMembers > 64 {
		return fmt.Errorf("max_room_members must be 2-64")
	}
	if c.RoomFuseMaxMessages < 2 {
		return fmt.Errorf("room_fuse_max_messages must be >= 2")
	}
	if c.RoomFuseWindowSecs < 60 {
		return fmt.Errorf("room_fuse_window_secs must be >= 60")
	}
	if c.MuseKeepaliveSecs < 0 || (c.MuseKeepaliveSecs > 0 && c.MuseKeepaliveSecs < 60) {
		return fmt.Errorf("muse_keepalive_secs must be 0 (disabled) or >= 60")
	}
	if c.MuseWakeCooldownSecs < 0 || (c.MuseWakeCooldownSecs > 0 && c.MuseWakeCooldownSecs < 60) {
		return fmt.Errorf("muse_wake_cooldown_secs must be 0 (default) or >= 60")
	}
	if c.MuseHTTPTimeoutSecs < 1 || c.MuseHTTPTimeoutSecs > 60 {
		return fmt.Errorf("muse_http_timeout_secs must be 1-60")
	}
	if c.MuseBaseURL != "" {
		if err := validateMuseBaseURL(c.MuseBaseURL); err != nil {
			return err
		}
	}
	if c.MuseProxyURL != "" {
		if err := validateMuseProxyURL(c.MuseProxyURL); err != nil {
			return err
		}
	}
	// Direct chat bounds are deliberately narrow (D9/D25). Even with the
	// deploy flag on, v1 cannot be configured above four connections.
	if c.MuseChatMaxConcurrent < 1 || c.MuseChatMaxConcurrent > 4 {
		return fmt.Errorf("muse_chat_max_concurrent must be 1-4")
	}
	if c.MuseChatDefaultBudgetSecs < 30 || c.MuseChatDefaultBudgetSecs > 300 {
		return fmt.Errorf("muse_chat_default_budget_secs must be 30-300")
	}
	if c.MuseChatMaxBudgetSecs < 30 || c.MuseChatMaxBudgetSecs > 300 ||
		c.MuseChatDefaultBudgetSecs > c.MuseChatMaxBudgetSecs {
		return fmt.Errorf("muse_chat_max_budget_secs must be 30-300 and >= default")
	}
	if c.MuseChatPollSecs < 1 || c.MuseChatPollSecs > 2 {
		return fmt.Errorf("muse_chat_poll_secs must be 1-2")
	}
	if c.MuseChatPerPeerPerMinute < 1 || c.MuseChatPerPeerPerMinute > 6 {
		return fmt.Errorf("muse_chat_per_peer_per_minute must be 1-6")
	}
	if c.MuseChatPerPeerPerHour < 1 || c.MuseChatPerPeerPerHour > 30 {
		return fmt.Errorf("muse_chat_per_peer_per_hour must be 1-30")
	}
	if c.MuseChatGlobalPerMinute < 1 || c.MuseChatGlobalPerMinute > 30 {
		return fmt.Errorf("muse_chat_global_per_minute must be 1-30")
	}
	if c.MuseTaskNudgeAfterSecs < 0 {
		return fmt.Errorf("muse_task_nudge_after_secs must be >= 0")
	}
	if c.MuseTaskNudgeCooldownSecs < 0 {
		return fmt.Errorf("muse_task_nudge_cooldown_secs must be >= 0")
	}
	if err := c.MCPGateway.Validate(); err != nil {
		return err
	}
	return nil
}

// validateMuseBaseURL keeps the cookie-bearing control plane on TLS except for
// loopback test servers. A path/query is rejected so the endpoint join is
// unambiguous.
func validateMuseBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("muse_base_url is not a valid URL")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("muse_base_url must be http(s)")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("muse_base_url must be an origin only (no userinfo/path/query/fragment)")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("muse_base_url must use https unless the host is loopback")
	}
	return nil
}

func validateMuseProxyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("muse_proxy_url is not a valid URL")
	}
	switch u.Scheme {
	case "http", "https", "socks5":
	default:
		return fmt.Errorf("muse_proxy_url must be http(s) or socks5")
	}
	if u.Fragment != "" {
		return fmt.Errorf("muse_proxy_url must not carry a fragment")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// BindAddr resolves listen_addr to a concrete "ip:port".
// "auto"/"tailnet" mean the Tailscale IPv4 (mirrors relay v2 behaviour);
// anything else is used verbatim (e.g. "127.0.0.1" for tests).
func (c *Config) BindAddr() string {
	switch c.ListenAddr {
	case "", "auto", "tailnet":
		if ip := tailscaleIPv4(); ip != "" {
			return fmt.Sprintf("%s:%d", ip, c.Port)
		}
		return fmt.Sprintf("127.0.0.1:%d", c.Port)
	default:
		if strings.Contains(c.ListenAddr, ":") {
			return c.ListenAddr
		}
		return fmt.Sprintf("%s:%d", c.ListenAddr, c.Port)
	}
}

// orCIDR defaults an empty trusted_proxy to loopback-only.
func orCIDR(s string) string {
	if s == "" {
		return "127.0.0.1/32"
	}
	return s
}

// TrustedProxyNet parses the configured trusted-proxy CIDR.
func (c *Config) TrustedProxyNet() *net.IPNet {
	_, n, err := net.ParseCIDR(orCIDR(c.TrustedProxy))
	if err != nil {
		_, n, _ = net.ParseCIDR("127.0.0.1/32")
	}
	return n
}

func tailscaleIPv4() string {
	out, err := exec.Command("tailscale", "ip", "-4").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		ip := strings.TrimSpace(line)
		if strings.HasPrefix(ip, "100.") {
			return ip
		}
	}
	return ""
}
