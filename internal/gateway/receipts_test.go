package gateway

import (
	"testing"

	"github.com/AlixWang/agent-relay/internal/config"
)

func TestStructuredReceiptsAndHealthCounters(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "muse")

	// 401 unauthorized (authed path).
	code, out := f.do(t, "GET", "/messages?for=alice", nil, "not-a-token")
	if code != 401 || out["code"] != "unauthorized" || out["next_action"] != "re_onboard" {
		t.Fatalf("unauthorized receipt: %d %+v", code, out)
	}
	if out["effects_applied"] != false || out["retryable"] != false {
		t.Fatalf("unauthorized flags: %+v", out)
	}

	// 403 forbidden (legacy writeErr path still uses the receipt envelope).
	code, out = f.do(t, "POST", "/messages",
		map[string]any{"id": "f1", "to": "bob", "from": "bob", "payload": "from mismatch body"}, f.tok["alice"])
	if code != 403 || out["code"] != "forbidden" || out["next_action"] != "stop" {
		t.Fatalf("forbidden receipt: %d %+v", code, out)
	}

	// 426 protocol outdated (checkVersion path).
	if err := f.srv.st.UpdatePeerCapabilities("alice", 0, "{}"); err != nil {
		t.Fatal(err)
	}
	code, out = f.do(t, "GET", "/messages?for=alice", nil, f.tok["alice"])
	if code != 426 || out["code"] != "protocol_outdated" || out["next_action"] != "re_onboard" {
		t.Fatalf("protocol receipt: %d %+v", code, out)
	}
	if err := f.srv.st.UpdatePeerCapabilities("alice", 1, "{}"); err != nil {
		t.Fatal(err)
	}

	// 400 bad_message (sendRejection path).
	code, out = f.do(t, "POST", "/messages",
		map[string]any{"id": "bad", "to": "bob", "from": "alice", "payload": ""}, f.tok["alice"])
	if code != 400 || out["code"] != "bad_message" || out["effects_applied"] != false {
		t.Fatalf("bad_message receipt: %d %+v", code, out)
	}

	// 409 duplicate_id: effect already applied, so the receipt says so.
	body := map[string]any{"id": "dup", "to": "bob", "from": "alice", "payload": "first duplicate attempt"}
	code, out = f.do(t, "POST", "/messages", body, f.tok["alice"])
	if code != 200 {
		t.Fatalf("send: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/messages", body, f.tok["alice"])
	if code != 409 || out["code"] != "duplicate_id" || out["effects_applied"] != true || out["next_action"] != "stop" {
		t.Fatalf("duplicate receipt: %d %+v", code, out)
	}

	cookie := f.adminLogin(t)
	code, out = f.doAuth(t, "GET", "/admin/health", nil, cookie)
	if code != 200 {
		t.Fatalf("health: %d %+v", code, out)
	}
	receipts, ok := out["receipts"].(map[string]any)
	if !ok {
		t.Fatalf("receipts missing: %+v", out)
	}
	if receipts["rejections_total"].(float64) < 4 {
		t.Fatalf("rejections_total: %+v", receipts)
	}
	byCode, ok := receipts["by_code"].(map[string]any)
	if !ok || byCode["unauthorized"] == nil || byCode["protocol_outdated"] == nil ||
		byCode["bad_message"] == nil || byCode["duplicate_id"] == nil {
		t.Fatalf("by_code: %+v", receipts)
	}
	code, out = f.doAuth(t, "GET", "/admin/config", nil, cookie)
	if code != 200 {
		t.Fatalf("config: %d", code)
	}
	for _, k := range []string{"max_delegation_depth", "max_dispatch_failures", "max_dag_nodes",
		"max_dag_edges", "stream_write_timeout_secs", "max_pre_auth_per_ip", "max_pre_auth_fails_per_min"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("config missing %s: %+v", k, out)
		}
	}
}

func TestPreAuthRejectionReceipt(t *testing.T) {
	f := newFixtureWithConfig(t, func(c *config.Config) {
		c.MaxPreAuthFailsPerMin = 1
		c.MaxPreAuthPerIP = 0
	})
	f.registerPeer(t, "alice", "muse")
	code, out := f.do(t, "GET", "/messages?for=alice", nil, "bad-1")
	if code != 401 {
		t.Fatalf("first bad token: %d %+v", code, out)
	}
	code, out = f.do(t, "GET", "/messages?for=alice", nil, "bad-2")
	if code != 429 || out["code"] != "pre_auth_rate_limited" {
		t.Fatalf("pre-auth receipt: %d %+v", code, out)
	}
	if out["retryable"] != true || out["next_action"] != "retry" {
		t.Fatalf("pre-auth flags: %+v", out)
	}
}
