package model

import (
	"encoding/json"
	"math"
	"testing"
)

// Per-inbound traffic coefficient (see coefficient.go): a client on a
// coefficient-2 inbound must always be counted 2x, and a coefficient-1
// inbound must behave exactly as before.
func TestDerivedXrayEmailRoundTrip(t *testing.T) {
	master := "alice"
	derived := DerivedXrayEmail(master, 13)
	if derived != "alice#ib-13" {
		t.Fatalf("DerivedXrayEmail = %q, want %q", derived, "alice#ib-13")
	}
	gotMaster, gotID, ok := ParseDerivedXrayEmail(derived)
	if !ok || gotMaster != master || gotID != 13 {
		t.Fatalf("ParseDerivedXrayEmail(%q) = (%q, %d, %v), want (%q, 13, true)", derived, gotMaster, gotID, ok, master)
	}
}

func TestParseDerivedXrayEmailRejectsPlainEmails(t *testing.T) {
	plain := []string{
		"alice",
		"alice@example.com",
		"alice#ib",
		"alice#ib-",
		"alice#ib-0",
		"alice#ib--1",
		"alice#ib-13x",
		"alice#ib-13 ",
		"#ib-13",
		"alice#ib-013",
	}
	for _, email := range plain {
		if _, _, ok := ParseDerivedXrayEmail(email); ok {
			t.Fatalf("ParseDerivedXrayEmail(%q) = ok, want not-ok", email)
		}
	}
}

func TestXrayEmail(t *testing.T) {
	plain := &Inbound{Id: 13, Protocol: VLESS, TrafficCoefficient: 1}
	if got := plain.XrayEmail("alice"); got != "alice" {
		t.Fatalf("coefficient 1: XrayEmail = %q, want %q", got, "alice")
	}
	doubled := &Inbound{Id: 13, Protocol: VLESS, TrafficCoefficient: 2}
	if got := doubled.XrayEmail("alice"); got != "alice#ib-13" {
		t.Fatalf("coefficient 2: XrayEmail = %q, want %q", got, "alice#ib-13")
	}
	// Idempotent: an already-derived email for this inbound is unchanged.
	if got := doubled.XrayEmail("alice#ib-13"); got != "alice#ib-13" {
		t.Fatalf("already derived: XrayEmail = %q, want %q", got, "alice#ib-13")
	}
	// Never stack derivations for another inbound.
	if got := doubled.XrayEmail("alice#ib-14"); got != "alice#ib-14" {
		t.Fatalf("other inbound: XrayEmail = %q, want %q", got, "alice#ib-14")
	}
	// A coefficient of 0 means "unset" and behaves as 1 (plain email).
	free := &Inbound{Id: 13, Protocol: VLESS, TrafficCoefficient: 0}
	if got := free.XrayEmail("alice"); got != "alice" {
		t.Fatalf("coefficient 0: XrayEmail = %q, want %q", got, "alice")
	}
}

func TestEffectiveTrafficCoefficient(t *testing.T) {
	nodeID := 7
	cases := []struct {
		name string
		ib   *Inbound
		want float64
	}{
		{"nil inbound", nil, 1},
		{"unset defaults to 1", &Inbound{Id: 13, Protocol: VLESS}, 1},
		{"coefficient 2", &Inbound{Id: 13, Protocol: VLESS, TrafficCoefficient: 2}, 2},
		{"coefficient 0 means unset, behaves as 1", &Inbound{Id: 13, Protocol: VLESS, TrafficCoefficient: 0}, 1},
		{"negative is defensive 1", &Inbound{Id: 13, Protocol: VLESS, TrafficCoefficient: -1}, 1},
		{"NaN is defensive 1", &Inbound{Id: 13, Protocol: VLESS, TrafficCoefficient: math.NaN()}, 1},
		{"+Inf is defensive 1", &Inbound{Id: 13, Protocol: VLESS, TrafficCoefficient: math.Inf(1)}, 1},
		{"node inbound is always 1", &Inbound{Id: 13, NodeID: &nodeID, Protocol: VLESS, TrafficCoefficient: 2}, 1},
		{"wireguard is always 1", &Inbound{Id: 13, Protocol: WireGuard, TrafficCoefficient: 2}, 1},
		{"mtproto is always 1", &Inbound{Id: 13, Protocol: MTProto, TrafficCoefficient: 2}, 1},
		{"tuic is always 1", &Inbound{Id: 13, Protocol: TUIC, TrafficCoefficient: 2}, 1},
		{"amneziawg is always 1", &Inbound{Id: 13, Protocol: AmneziaWG, TrafficCoefficient: 2}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.ib.EffectiveTrafficCoefficient(); got != tc.want {
				t.Fatalf("EffectiveTrafficCoefficient = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestScaleTraffic(t *testing.T) {
	cases := []struct {
		raw   int64
		coeff float64
		want  int64
	}{
		{100, 1, 100},
		{100, 2, 200},
		{100, 0, 100},   // 0 means unset, behaves as 1
		{101, 1.5, 152}, // 151.5 rounds to 152
		{0, 2, 0},
		{1 << 62, 4, math.MaxInt64},       // would wrap negative without saturation
		{100, math.Inf(1), math.MaxInt64}, // non-finite must never produce a negative count
		{0, math.Inf(1), 0},               // 0 * Inf is NaN: keep the raw zero
		{100, math.NaN(), 100},            // NaN is unusable: keep the raw value
	}
	for _, tc := range cases {
		if got := ScaleTraffic(tc.raw, tc.coeff); got != tc.want {
			t.Fatalf("ScaleTraffic(%d, %v) = %d, want %d", tc.raw, tc.coeff, got, tc.want)
		}
	}
}

func TestScaleTrafficWithRemainderCarriesFraction(t *testing.T) {
	// Coefficient 0.5 with 1-byte deltas: per-poll rounding recorded 1
	// byte every poll (double). With the remainder carried, 1000 raw
	// bytes record exactly 500.
	var total int64
	var remainder float64
	for range 1000 {
		var scaled int64
		scaled, remainder = ScaleTrafficWithRemainder(1, 0.5, remainder)
		total += scaled
	}
	if total != 500 {
		t.Fatalf("scaled total = %d, want 500", total)
	}
	if math.Abs(remainder) > 0.5 {
		t.Fatalf("remainder = %v, want within half a byte", remainder)
	}
	// Coefficient 1 / unset passes raw through and keeps the remainder.
	if scaled, rem := ScaleTrafficWithRemainder(100, 1, 0.25); scaled != 100 || rem != 0.25 {
		t.Fatalf("coefficient 1 = (%d, %v), want (100, 0.25)", scaled, rem)
	}
	if scaled, rem := ScaleTrafficWithRemainder(100, 0, -0.25); scaled != 100 || rem != -0.25 {
		t.Fatalf("coefficient 0 = (%d, %v), want (100, -0.25)", scaled, rem)
	}
	// Saturation clears the remainder instead of wrapping.
	if scaled, rem := ScaleTrafficWithRemainder(1<<62, 4, 0.5); scaled != math.MaxInt64 || rem != 0 {
		t.Fatalf("saturation = (%d, %v), want (MaxInt64, 0)", scaled, rem)
	}
	// A corrupt stored remainder is sanitized, never amplified.
	if scaled, rem := ScaleTrafficWithRemainder(10, 2, math.NaN()); scaled != 20 || rem != 0 {
		t.Fatalf("NaN remainder = (%d, %v), want (20, 0)", scaled, rem)
	}
}

func TestGenXrayInboundConfigDerivesEmails(t *testing.T) {
	settings := `{"clients": [{"email": "alice", "id": "11111111-1111-4111-8111-111111111111"}, {"email": "bob", "id": "22222222-2222-4222-8222-222222222222"}]}`
	doubled := &Inbound{Id: 13, Protocol: VLESS, Tag: "vless-13", Port: 443, Settings: settings}
	doubled.TrafficCoefficient = 2
	cfg := doubled.GenXrayInboundConfig()
	var parsed map[string]any
	raw, err := json.Marshal(cfg.Settings)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	clients, ok := parsed["clients"].([]any)
	if !ok || len(clients) != 2 {
		t.Fatalf("settings clients = %#v, want 2 entries", parsed["clients"])
	}
	got := []string{
		clients[0].(map[string]any)["email"].(string),
		clients[1].(map[string]any)["email"].(string),
	}
	if got[0] != "alice#ib-13" || got[1] != "bob#ib-13" {
		t.Fatalf("derived emails = %v, want [alice#ib-13 bob#ib-13]", got)
	}

	// Coefficient 1 leaves the settings byte-identical (no rewrite).
	plain := &Inbound{Id: 13, Protocol: VLESS, Tag: "vless-13", Port: 443, Settings: settings}
	plain.TrafficCoefficient = 1
	cfg = plain.GenXrayInboundConfig()
	raw, err = json.Marshal(cfg.Settings)
	if err != nil {
		t.Fatalf("marshal plain settings: %v", err)
	}
	var plainParsed map[string]any
	if err := json.Unmarshal(raw, &plainParsed); err != nil {
		t.Fatalf("unmarshal plain settings: %v", err)
	}
	plainClients := plainParsed["clients"].([]any)
	if plainClients[0].(map[string]any)["email"].(string) != "alice" {
		t.Fatalf("coefficient 1 rewrote the email: %v", plainClients[0])
	}
	// The stored settings string itself is never mutated by the transform.
	if doubled.Settings != settings {
		t.Fatalf("GenXrayInboundConfig mutated stored settings")
	}
}
