/**
 * Tests for FindProvider and the Registrations capability contract.
 */
package providers

import (
	"testing"

	"github.com/senna-lang/herdr-agent-usage/internal/provider"
)

func TestFindProvider_Registered(t *testing.T) {
	for _, id := range []string{"claude", "codex", "grok", "hermes", "omp", "pi", "opencode"} {
		p := FindProvider(id)
		if p == nil || p.AgentID() != id {
			t.Fatalf("%s: got %#v", id, p)
		}
	}
}

func TestFindProvider_Unknown(t *testing.T) {
	if FindProvider("unknown-agent") != nil {
		t.Fatal("expected nil")
	}
}

// TestRegistrations_EveryProviderHasACapability guards against a provider
// being registered with an empty Capabilities slice, which would silently
// exclude it from every internal/limits table that derives from
// IDsWithCapability instead of failing loud.
func TestRegistrations_EveryProviderHasACapability(t *testing.T) {
	for _, r := range Registrations {
		if len(r.Capabilities) == 0 {
			t.Errorf("%s: registered with no declared capabilities", r.Provider.AgentID())
		}
	}
}

// TestRegistrations_ResponseTimingsMatchContract keeps the declared
// throughput capability and the implemented contract in lockstep, so the
// throughput collector (which type-asserts the contract) and anything that
// reads the capability can never disagree about a provider.
func TestRegistrations_ResponseTimingsMatchContract(t *testing.T) {
	for _, r := range Registrations {
		_, implements := r.Provider.(provider.ResponseTimingProvider)
		if declared := r.Has(CapResponseTimings); declared != implements {
			t.Errorf("%s: declares CapResponseTimings=%t but implements ResponseTimingProvider=%t",
				r.Provider.AgentID(), declared, implements)
		}
	}
}

// TestRegistrations_CapabilitiesArePartition asserts the capability set
// classifies every registered provider exactly once: a provider either owns
// subscription quota, routes to another provider's collector, or reports
// context only. A newly registered provider that declares none (or more than
// one) fails here instead of silently missing from, or wrongly appearing in,
// every dependent internal/limits table.
func TestRegistrations_CapabilitiesArePartition(t *testing.T) {
	partition := []Capability{CapOwnsSubscriptionQuota, CapRoutesToCollector, CapContextOnly}
	for _, r := range Registrations {
		id := r.Provider.AgentID()
		declared := 0
		for _, cap := range partition {
			want := r.Has(cap)
			if got := ProviderHasCapability(id, cap); got != want {
				t.Errorf("ProviderHasCapability(%q, %v) = %t, want %t", id, cap, got, want)
			}
			if want {
				declared++
			}
		}
		if declared != 1 {
			t.Errorf("%s: must declare exactly one partition capability, declared %d", id, declared)
		}
	}
}
