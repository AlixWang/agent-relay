package stages

import (
	"strconv"
	"strings"
	"testing"
)

func TestRankAndOrderCase(t *testing.T) {
	seen := map[string]bool{}
	for i, stage := range All {
		if seen[stage] {
			t.Fatalf("duplicate stage %q", stage)
		}
		seen[stage] = true
		if Rank(stage) != i {
			t.Fatalf("Rank(%q)=%d want %d", stage, Rank(stage), i)
		}
		if !strings.Contains(OrderCase("t.stage"), "WHEN '"+stage+"' THEN "+strconv.Itoa(i)) {
			t.Fatalf("OrderCase missing %q rank %d", stage, i)
		}
	}
	if Rank("unknown") != len(All) {
		t.Fatalf("unknown rank: %d", Rank("unknown"))
	}
	if !Attention(PersonApproval) || Attention(Working) {
		t.Fatal("attention prefix rule broken")
	}
}

func TestOrchestrationStages(t *testing.T) {
	if Rank(WaitingDeps) <= Rank(Queued) || Rank(WaitingDeps) >= Rank(Done) {
		t.Fatalf("waiting_deps rank %d not between queued and done", Rank(WaitingDeps))
	}
	if Rank(PersonDepFailed) <= Rank(PersonBlocked) || Rank(PersonDepFailed) >= Rank(PersonCircuitBroken) ||
		Rank(PersonCircuitBroken) >= Rank(PersonFailed) {
		t.Fatalf("person dependency/circuit ordering wrong: dep=%d circuit=%d failed=%d",
			Rank(PersonDepFailed), Rank(PersonCircuitBroken), Rank(PersonFailed))
	}
	// A waiting ticket must never be shown as executor-offline, even with an
	// expired lease or no presence.
	if stage, _, _ := Effective(WaitingDeps, 0, 1000, 300, true); stage != WaitingDeps {
		t.Fatalf("waiting_deps overlaid to %q", stage)
	}
	if stage, attention, _ := Effective(PersonDepFailed, 0, 1000, 300, true); stage != PersonDepFailed || !attention {
		t.Fatalf("person/dep_failed overlaid to %q attention=%v", stage, attention)
	}
	if stage, attention, _ := Effective(PersonCircuitBroken, 0, 1000, 300, true); stage != PersonCircuitBroken || !attention {
		t.Fatalf("person/circuit_broken overlaid to %q attention=%v", stage, attention)
	}
}
