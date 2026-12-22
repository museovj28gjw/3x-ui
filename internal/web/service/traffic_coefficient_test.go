package service

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// Per-inbound traffic coefficient (see model/coefficient.go): a client on a
// coefficient-2 inbound must always be counted 2x, and a coefficient-1
// inbound must behave exactly as before. Xray reports the derived email
// ("master#ib-<id>"); accounting maps it back to the master and scales.
func TestAddTrafficAppliesPerInboundCoefficient(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}

	// Tunnel inbound: coefficient 2. Direct inbound: coefficient 1.
	tunnel := &model.Inbound{UserId: 1, Tag: "tunnel", Enable: true, Port: 44001, Protocol: model.VLESS, TrafficCoefficient: 2, Settings: `{"clients":[]}`}
	if err := db.Create(tunnel).Error; err != nil {
		t.Fatalf("seed tunnel inbound: %v", err)
	}
	direct := &model.Inbound{UserId: 1, Tag: "direct", Enable: true, Port: 44002, Protocol: model.VLESS, TrafficCoefficient: 1, Settings: `{"clients":[]}`}
	if err := db.Create(direct).Error; err != nil {
		t.Fatalf("seed direct inbound: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: "alice", Enable: true}).Error; err != nil {
		t.Fatalf("seed alice traffic: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: "bob", Enable: true}).Error; err != nil {
		t.Fatalf("seed bob traffic: %v", err)
	}

	// Alice moves 100/100 on the coefficient-2 tunnel inbound (Xray reports
	// the derived email); Bob moves 100/100 on the coefficient-1 inbound.
	derived := model.DerivedXrayEmail("alice", tunnel.Id)
	batch := []*xray.ClientTraffic{
		{Email: derived, Up: 100, Down: 100},
		{Email: "bob", Up: 100, Down: 100},
	}
	if _, _, err := svc.AddTraffic(nil, batch); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	alice := readTraffic(t, db, "alice")
	if alice.Up != 200 || alice.Down != 200 {
		t.Fatalf("alice traffic = (%d,%d), want (200,200) — coefficient 2 not applied", alice.Up, alice.Down)
	}
	bob := readTraffic(t, db, "bob")
	if bob.Up != 100 || bob.Down != 100 {
		t.Fatalf("bob traffic = (%d,%d), want (100,100) — coefficient 1 changed behavior", bob.Up, bob.Down)
	}
	// No phantom row is created for the derived email.
	var derivedRow xray.ClientTraffic
	if err := db.Where("email = ?", derived).First(&derivedRow).Error; err == nil {
		t.Fatalf("derived email %q got its own client_traffics row", derived)
	}
}

func TestApplyTrafficCoefficientsCarriesRemainderAndRollsBack(t *testing.T) {
	db := initTrafficTestDB(t)
	ib := &model.Inbound{UserId: 1, Tag: "tunnel", Enable: true, Port: 44006, Protocol: model.VLESS, TrafficCoefficient: 0.5, Settings: `{"clients":[]}`}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	derived := model.DerivedXrayEmail("alice", ib.Id)

	// A rolled-back poll must not commit its remainder: the next poll
	// behaves like the first sample, not the second.
	err := db.Transaction(func(tx *gorm.DB) error {
		if _, err := applyTrafficCoefficients(tx, []*xray.ClientTraffic{{Email: derived, Up: 1, Down: 1}}); err != nil {
			return err
		}
		return errors.New("force rollback")
	})
	if err == nil {
		t.Fatal("transaction unexpectedly succeeded")
	}

	// Two committed 1-byte polls at coefficient 0.5 record 1 byte total
	// per direction (per-poll rounding recorded 2).
	var totalUp, totalDown int64
	wantEach := []int64{1, 0}
	for i := range 2 {
		var scaled []*xray.ClientTraffic
		err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			scaled, err = applyTrafficCoefficients(tx, []*xray.ClientTraffic{{Email: derived, Up: 1, Down: 1}})
			return err
		})
		if err != nil {
			t.Fatalf("applyTrafficCoefficients: %v", err)
		}
		if scaled[0].Up != wantEach[i] || scaled[0].Down != wantEach[i] {
			t.Fatalf("poll %d scaled = (%d,%d), want (%d,%d) — rollback leaked its remainder", i, scaled[0].Up, scaled[0].Down, wantEach[i], wantEach[i])
		}
		totalUp += scaled[0].Up
		totalDown += scaled[0].Down
	}
	if totalUp != 1 || totalDown != 1 {
		t.Fatalf("scaled totals = (%d,%d), want (1,1)", totalUp, totalDown)
	}
}

func TestAddTrafficDerivedEmailStillCountsAfterCoefficientLowered(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}

	ib := &model.Inbound{UserId: 1, Tag: "tunnel", Enable: true, Port: 44003, Protocol: model.VLESS, TrafficCoefficient: 2, Settings: `{"clients":[]}`}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: "alice", Enable: true}).Error; err != nil {
		t.Fatalf("seed alice traffic: %v", err)
	}
	derived := model.DerivedXrayEmail("alice", ib.Id)

	// Coefficient lowered to 1 while Xray still holds the derived user:
	// traffic arriving under the derived email must still land on the
	// master, counted 1x — never silently dropped.
	if err := db.Model(ib).Update("traffic_coefficient", 1).Error; err != nil {
		t.Fatalf("lower coefficient: %v", err)
	}
	if _, _, err := svc.AddTraffic(nil, []*xray.ClientTraffic{{Email: derived, Up: 100, Down: 100}}); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	alice := readTraffic(t, db, "alice")
	if alice.Up != 100 || alice.Down != 100 {
		t.Fatalf("alice traffic = (%d,%d), want (100,100) after coefficient lowered to 1", alice.Up, alice.Down)
	}
}

func TestAddTrafficCoefficientDoesNotDoubleCountOnRetry(t *testing.T) {
	// The same batch committed twice (same batch id) must count once:
	// the receipt dedup in xray_traffic_receipt.go makes retries
	// idempotent, and the coefficient scaling must not break that.
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	db := database.GetDB()
	svc := &InboundService{}

	ib := &model.Inbound{UserId: 1, Tag: "tunnel", Enable: true, Port: 44004, Protocol: model.VLESS, TrafficCoefficient: 2, Settings: `{"clients":[]}`}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: "alice", Enable: true}).Error; err != nil {
		t.Fatalf("seed alice traffic: %v", err)
	}
	derived := model.DerivedXrayEmail("alice", ib.Id)
	batch := []*xray.ClientTraffic{{Email: derived, Up: 100, Down: 100}}

	if _, _, err := svc.AddXrayTrafficBatch("batch-coeff-retry", nil, batch); err != nil {
		t.Fatalf("first AddXrayTrafficBatch: %v", err)
	}
	if _, _, err := svc.AddXrayTrafficBatch("batch-coeff-retry", nil, batch); err != nil {
		t.Fatalf("retry AddXrayTrafficBatch: %v", err)
	}
	alice := readTraffic(t, db, "alice")
	if alice.Up != 200 || alice.Down != 200 {
		t.Fatalf("alice traffic = (%d,%d), want (200,200) — retry double-counted", alice.Up, alice.Down)
	}
}

func TestUpdateInboundPersistsTrafficCoefficient(t *testing.T) {
	setupBulkDB(t)
	inboundSvc := &InboundService{}
	ib := mkInbound(t, 44005, model.VLESS, clientsSettings(t, nil))
	loaded, err := inboundSvc.GetInbound(ib.Id)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.TrafficCoefficient != 1 {
		t.Fatalf("fresh inbound coefficient = %v, want 1 (DB default)", loaded.TrafficCoefficient)
	}
	loaded.TrafficCoefficient = 2
	if _, _, err := inboundSvc.UpdateInbound(loaded); err != nil {
		t.Fatalf("UpdateInbound: %v", err)
	}
	saved, err := inboundSvc.GetInbound(ib.Id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.TrafficCoefficient != 2 {
		t.Fatalf("saved coefficient = %v, want 2 — UpdateInbound did not persist it", saved.TrafficCoefficient)
	}
	// Lowering it back to 1 also persists.
	saved.TrafficCoefficient = 1
	if _, _, err := inboundSvc.UpdateInbound(saved); err != nil {
		t.Fatalf("UpdateInbound (lower): %v", err)
	}
	reloaded, err := inboundSvc.GetInbound(ib.Id)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.TrafficCoefficient != 1 {
		t.Fatalf("reloaded coefficient = %v, want 1", reloaded.TrafficCoefficient)
	}
	// An update payload that omits trafficCoefficient arrives as 0
	// (older client / partial API) and must preserve the stored value
	// instead of silently resetting the effective coefficient to 1.
	reloaded.TrafficCoefficient = 2
	if _, _, err := inboundSvc.UpdateInbound(reloaded); err != nil {
		t.Fatalf("UpdateInbound (set 2 again): %v", err)
	}
	reloaded.TrafficCoefficient = 0
	if _, _, err := inboundSvc.UpdateInbound(reloaded); err != nil {
		t.Fatalf("UpdateInbound (omitted coefficient): %v", err)
	}
	preserved, err := inboundSvc.GetInbound(ib.Id)
	if err != nil {
		t.Fatal(err)
	}
	if preserved.TrafficCoefficient != 2 {
		t.Fatalf("coefficient after omitted update = %v, want 2 (preserved)", preserved.TrafficCoefficient)
	}
}

func TestMapOnlineUsersToMaster(t *testing.T) {
	users := []xray.OnlineUser{
		{Email: "alice#ib-13", IPs: []xray.OnlineIP{{IP: "1.2.3.4", LastSeen: 100}}},
		{Email: "alice#ib-14", IPs: []xray.OnlineIP{{IP: "5.6.7.8", LastSeen: 200}, {IP: "1.2.3.4", LastSeen: 150}}},
		{Email: "bob", IPs: []xray.OnlineIP{{IP: "9.9.9.9", LastSeen: 50}}},
	}
	mapped := mapOnlineUsersToMaster(users)
	if len(mapped) != 2 {
		t.Fatalf("mapped users = %d, want 2 (alice merged, bob)", len(mapped))
	}
	var alice *xray.OnlineUser
	for i := range mapped {
		if mapped[i].Email == "alice" {
			alice = &mapped[i]
		}
		if mapped[i].Email == "alice#ib-13" || mapped[i].Email == "alice#ib-14" {
			t.Fatalf("derived email leaked into online users: %q", mapped[i].Email)
		}
	}
	if alice == nil {
		t.Fatal("alice missing from mapped online users")
	}
	if len(alice.IPs) != 2 {
		t.Fatalf("alice IPs = %d, want 2 (union of both inbounds)", len(alice.IPs))
	}
	for _, ip := range alice.IPs {
		if ip.IP == "1.2.3.4" && ip.LastSeen != 150 {
			t.Fatalf("alice 1.2.3.4 LastSeen = %d, want 150 (latest)", ip.LastSeen)
		}
	}
	// Input is not mutated.
	if users[0].Email != "alice#ib-13" {
		t.Fatalf("input mutated: users[0].Email = %q", users[0].Email)
	}
}

func TestValidateNodeTrafficCoefficient(t *testing.T) {
	node := 7
	cases := []struct {
		name    string
		nodeID  *int
		coeff   float64
		wantErr bool
	}{
		{"local inbound may scale", nil, 2, false},
		{"node inbound at 1x", &node, 1, false},
		{"node inbound unset", &node, 0, false},
		{"node inbound cannot scale up", &node, 2, true},
		{"node inbound cannot scale down", &node, 0.5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateNodeTrafficCoefficient(&model.Inbound{NodeID: tc.nodeID, TrafficCoefficient: tc.coeff})
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateNodeTrafficCoefficient err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
