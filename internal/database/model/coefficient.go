package model

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// Per-inbound traffic coefficient (TrafficCoefficient on Inbound).
//
// Xray only reports two counter families: per-user (summed across ALL
// inbounds) and per-inbound (summed across ALL users). There is no
// per-(user, inbound) counter, so a coefficient cannot be applied by
// multiplying at commit time — the tunnel part of a client's traffic is
// not recorded anywhere. This file implements the split that makes it
// possible, using a derived Xray identity:
//
//   - Xray counts traffic by *email* but authenticates by *UUID*. A
//     client's subscription link carries only the UUID, so the panel can
//     give the same client a different email per inbound without changing
//     any link.
//   - For a local inbound whose TrafficCoefficient != 1, the email handed
//     to Xray is the derived form "master#ib-<inboundID>" (e.g.
//     "alice#ib-13"). Xray then emits a separate user>>> counter for that
//     inbound, and the accounting layer maps it back to the master email
//     and multiplies by the inbound's coefficient before committing.
//   - For coefficient 1 (the default) the plain master email is used, so
//     existing inbounds behave exactly as before.
//
// The derived email exists ONLY in what Xray sees (the generated config
// and the AddUser calls). It is NEVER written to the clients,
// client_traffics, or client_inbounds tables, and never appears in a
// subscription link. Every boundary that consumes Xray emails must map
// derived emails back to master emails (see ParseDerivedXrayEmail).
//
// Scope: local Xray inbounds only (NodeID == nil). Node inbounds ignore
// the coefficient and are always counted 1x; a coefficient must not be
// set on an inbound that is synced to/from a node.

// TrafficCoefficientRemainder stores the fractional byte left over after
// scaling one client's traffic on one coefficient inbound, so rounding
// error does not accumulate across polls (see ScaleTrafficWithRemainder).
// Keyed by master email + inbound; up and down carry independent
// remainders. Rows are written inside the traffic transaction, so a
// rolled-back poll rolls its remainder back too. The table is created by
// the panel's normal AutoMigrate; the install method is unchanged.
type TrafficCoefficientRemainder struct {
	MasterEmail   string  `gorm:"primaryKey;not null"`
	InboundID     int     `gorm:"primaryKey;not null"`
	UpRemainder   float64 `gorm:"not null;default:0"`
	DownRemainder float64 `gorm:"not null;default:0"`
}

// derivedEmailSep separates the master email from the inbound id in a
// derived Xray identity. The accounting layer only treats an email as
// derived when the referenced inbound exists with a coefficient != 1,
// and client creation rejects emails matching the derived pattern (see
// validateClientEmail), so a real client email cannot collide with one.
const derivedEmailSep = "#ib-"

// DerivedXrayEmail returns the Xray-facing identity for a client on one
// inbound. It is deterministic and reversible via ParseDerivedXrayEmail.
func DerivedXrayEmail(masterEmail string, inboundID int) string {
	return masterEmail + derivedEmailSep + strconv.Itoa(inboundID)
}

// ParseDerivedXrayEmail splits a derived Xray identity back into its
// master email and inbound id. ok is false for a plain (master) email.
// The parse is strict: the suffix must be exactly "#ib-<digits>" with a
// non-empty master part, so ordinary emails never match.
func ParseDerivedXrayEmail(email string) (master string, inboundID int, ok bool) {
	idx := strings.LastIndex(email, derivedEmailSep)
	if idx <= 0 {
		return "", 0, false
	}
	master = email[:idx]
	idStr := email[idx+len(derivedEmailSep):]
	if master == "" || idStr == "" {
		return "", 0, false
	}
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		return "", 0, false
	}
	// The suffix must be the whole remainder (no trailing junk).
	if strconv.Itoa(id) != idStr {
		return "", 0, false
	}
	return master, id, true
}

// IsDerivedXrayEmail reports whether email is a derived Xray identity.
func IsDerivedXrayEmail(email string) bool {
	_, _, ok := ParseDerivedXrayEmail(email)
	return ok
}

// coefficientApplies reports whether the per-inbound traffic coefficient
// applies to this inbound at all: only local Xray inbounds whose traffic
// Xray counts by user email. Node inbounds are excluded (the node reports
// their traffic under the master email, so a coefficient there would be
// silently ignored), and so are protocols with their own accounting
// (WireGuard, MTProto, TUIC, AmneziaWG) whose traffic never passes
// through Xray's per-user counters.
func (i *Inbound) coefficientApplies() bool {
	if i == nil || i.NodeID != nil {
		return false
	}
	switch i.Protocol {
	case WireGuard, MTProto, TUIC, AmneziaWG:
		return false
	}
	return true
}

// EffectiveTrafficCoefficient returns the multiplier applied to traffic on
// this inbound: 1 for an inbound the coefficient does not apply to, or a
// coefficient that was never set. A stored 0 is also treated as 1: the Go
// zero value is 0, so a 0 must mean "unset", never "free" — otherwise any
// inbound built in memory without the field would silently stop counting
// traffic. Negative and non-finite values are treated as 1 for the same
// reason (the API validates the range, but the DB could hold anything).
func (i *Inbound) EffectiveTrafficCoefficient() float64 {
	if !i.coefficientApplies() {
		return 1
	}
	if i.TrafficCoefficient <= 0 || math.IsNaN(i.TrafficCoefficient) || math.IsInf(i.TrafficCoefficient, 0) {
		return 1
	}
	return i.TrafficCoefficient
}

// XrayEmail returns the email Xray should see for this client on this
// inbound: the derived identity when the coefficient differs from 1,
// otherwise the plain master email. Idempotent: an already-derived email
// for this inbound is returned unchanged, and a derived email for a
// different inbound is never re-derived.
func (i *Inbound) XrayEmail(masterEmail string) string {
	if !i.coefficientApplies() {
		return masterEmail
	}
	if i.EffectiveTrafficCoefficient() == 1 {
		return masterEmail
	}
	if _, id, ok := ParseDerivedXrayEmail(masterEmail); ok && id == i.Id {
		return masterEmail
	}
	if _, _, ok := ParseDerivedXrayEmail(masterEmail); ok {
		// Already derived for another inbound: do not stack derivations.
		return masterEmail
	}
	return DerivedXrayEmail(masterEmail, i.Id)
}

// rewriteSettingsClientEmails rewrites the "email" of every entry in the
// settings JSON "clients" array using fn, and returns the new settings.
// It is a no-op (returns the input unchanged) when the settings are not
// valid JSON, have no "clients" array, or no email changes. It never
// touches anything outside the clients' email fields.
func rewriteSettingsClientEmails(settings string, fn func(email string) string) (string, bool) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	clients, ok := parsed["clients"].([]any)
	if !ok {
		return settings, false
	}
	changed := false
	for i := range clients {
		cm, ok := clients[i].(map[string]any)
		if !ok {
			continue
		}
		email, _ := cm["email"].(string)
		if email == "" {
			continue
		}
		if next := fn(email); next != email {
			cm["email"] = next
			clients[i] = cm
			changed = true
		}
	}
	if !changed {
		return settings, false
	}
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

// ScaleTraffic multiplies raw byte counts by the coefficient, rounding to
// the nearest whole byte. Rounding error is at most half a byte per poll.
// A coefficient <= 0 is treated as 1 (unset), matching
// EffectiveTrafficCoefficient. Results saturate instead of overflowing int64.
func ScaleTraffic(raw int64, coefficient float64) int64 {
	if coefficient <= 0 || coefficient == 1 {
		return raw
	}
	scaled := math.Round(float64(raw) * coefficient)
	switch {
	case math.IsNaN(scaled):
		return raw
	case scaled >= math.MaxInt64:
		return math.MaxInt64
	case scaled <= math.MinInt64:
		return math.MinInt64
	}
	return int64(scaled)
}

// ScaleTrafficWithRemainder is ScaleTraffic carrying the fractional part
// across polls: remainder is the signed fraction of a byte left over from
// previous deltas for the same client/inbound/direction, and the returned
// remainder is what is left after this delta. Cumulative recorded traffic
// therefore stays within half a byte of cumulative raw*coefficient instead
// of drifting by up to half a byte per poll (coefficient 0.5 with 1-byte
// deltas records 1, 0, 1, 0, ... — exactly half in total).
// A coefficient <= 0 or == 1 records raw unchanged and keeps the remainder
// for when a real coefficient applies again. Saturation and non-finite
// defenses match ScaleTraffic; a saturated result clears the remainder.
func ScaleTrafficWithRemainder(raw int64, coefficient, remainder float64) (int64, float64) {
	if math.IsNaN(remainder) || math.IsInf(remainder, 0) {
		remainder = 0
	}
	// Only the fractional part is meaningful; drop any whole bytes a
	// corrupt stored value might carry.
	remainder -= math.Trunc(remainder)
	if coefficient <= 0 || coefficient == 1 {
		return raw, remainder
	}
	if math.IsNaN(coefficient) || math.IsInf(coefficient, 0) {
		return ScaleTraffic(raw, coefficient), remainder
	}
	scaled := float64(raw)*coefficient + remainder
	switch {
	case math.IsNaN(scaled):
		return raw, remainder
	case scaled >= math.MaxInt64:
		return math.MaxInt64, 0
	case scaled <= math.MinInt64:
		return math.MinInt64, 0
	}
	rounded := math.Round(scaled)
	if rounded >= math.MaxInt64 {
		return math.MaxInt64, 0
	}
	if rounded <= math.MinInt64 {
		return math.MinInt64, 0
	}
	return int64(rounded), scaled - rounded
}
