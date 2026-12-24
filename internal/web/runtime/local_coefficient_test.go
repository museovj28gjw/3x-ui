package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// captureCore records the emails Xray was actually handed and can fail
// removals for specific emails with an Xray-style not-found error.
type captureCore struct {
	command.UnimplementedHandlerServiceServer
	mu          sync.Mutex
	added       []string
	removed     []string
	missingUser map[string]bool
}

func (c *captureCore) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	op, err := req.GetOperation().GetInstance()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch v := op.(type) {
	case *command.AddUserOperation:
		c.added = append(c.added, v.GetUser().GetEmail())
	case *command.RemoveUserOperation:
		c.removed = append(c.removed, v.GetEmail())
		if c.missingUser[v.GetEmail()] {
			return nil, status.Errorf(codes.Unknown, "User %s not found.", v.GetEmail())
		}
	}
	return &command.AlterInboundResponse{}, nil
}

func coeffInbound(coeff float64) *model.Inbound {
	return &model.Inbound{
		Id: 13, Tag: "tunnel", Protocol: model.VLESS,
		TrafficCoefficient: coeff, Settings: `{"clients":[]}`,
	}
}

func TestAddUsersDerivesEmailForCoefficient(t *testing.T) {
	core := &captureCore{}
	handler := &batchCaptureHandlerServer{respond: func(ctx context.Context, req *command.AlterInboundRequest) error {
		_, err := core.AlterInbound(ctx, req)
		return err
	}}
	port := startBatchCaptureCore(t, handler)
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})

	user := map[string]any{"email": "alice", "id": "11111111-1111-1111-1111-111111111111"}
	errs := local.AddUsers(context.Background(), coeffInbound(2), []UserAddOp{{User: user}})
	if errs[0] != nil {
		t.Fatalf("AddUsers coefficient 2: %v", errs[0])
	}
	if len(core.added) != 1 || core.added[0] != "alice#ib-13" {
		t.Fatalf("Xray received emails %v, want [alice#ib-13]", core.added)
	}
	if user["email"] != "alice" {
		t.Fatalf("caller map mutated: email = %v, want alice", user["email"])
	}

	core.added = nil
	errs = local.AddUsers(context.Background(), coeffInbound(1), []UserAddOp{{User: user}})
	if errs[0] != nil {
		t.Fatalf("AddUsers coefficient 1: %v", errs[0])
	}
	if len(core.added) != 1 || core.added[0] != "alice" {
		t.Fatalf("Xray received emails %v, want [alice] at coefficient 1", core.added)
	}
}

func TestRemoveUsersTargetsDerivedEmailWithLegacyFallback(t *testing.T) {
	// Derived identity missing (client was added by the pre-fix batch
	// path under the master email): removal must fall back and succeed.
	core := &captureCore{missingUser: map[string]bool{"alice#ib-13": true}}
	handler := &batchCaptureHandlerServer{respond: func(ctx context.Context, req *command.AlterInboundRequest) error {
		_, err := core.AlterInbound(ctx, req)
		return err
	}}
	port := startBatchCaptureCore(t, handler)
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})

	errs := local.RemoveUsers(context.Background(), coeffInbound(2), []string{"alice"})
	if errs[0] != nil {
		t.Fatalf("RemoveUsers with legacy master identity: %v", errs[0])
	}
	if len(core.removed) != 2 || core.removed[0] != "alice#ib-13" || core.removed[1] != "alice" {
		t.Fatalf("removals attempted %v, want [alice#ib-13 alice]", core.removed)
	}
}

func TestRemoveUserNotFoundErrorUsesMasterEmail(t *testing.T) {
	core := &captureCore{missingUser: map[string]bool{"alice#ib-13": true, "alice": true}}
	handler := &batchCaptureHandlerServer{respond: func(ctx context.Context, req *command.AlterInboundRequest) error {
		_, err := core.AlterInbound(ctx, req)
		return err
	}}
	port := startBatchCaptureCore(t, handler)
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})

	err := local.RemoveUser(context.Background(), coeffInbound(2), "alice")
	if err == nil {
		t.Fatal("RemoveUser absent user: nil error, want not found")
	}
	if !strings.Contains(err.Error(), "User alice not found.") {
		t.Fatalf("error = %q, want it to contain %q", err.Error(), "User alice not found.")
	}
	if strings.Contains(err.Error(), "#ib-") {
		t.Fatalf("error leaks derived identity: %q", err.Error())
	}
	// The gRPC status must survive normalization for UserRemovalConfirmed.
	if status.Code(errors.Unwrap(err)) != codes.Unknown && status.Code(err) != codes.Unknown {
		t.Fatalf("normalized error lost gRPC status: %v", err)
	}
}

func TestRemoveUserCoefficientLoweredFallsBackToDerived(t *testing.T) {
	// Coefficient lowered 2 -> 1 while Xray still holds the derived user.
	core := &captureCore{missingUser: map[string]bool{"alice": true}}
	handler := &batchCaptureHandlerServer{respond: func(ctx context.Context, req *command.AlterInboundRequest) error {
		_, err := core.AlterInbound(ctx, req)
		return err
	}}
	port := startBatchCaptureCore(t, handler)
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})

	if err := local.RemoveUser(context.Background(), coeffInbound(1), "alice"); err != nil {
		t.Fatalf("RemoveUser after coefficient lowered: %v", err)
	}
	if len(core.removed) != 2 || core.removed[0] != "alice" || core.removed[1] != "alice#ib-13" {
		t.Fatalf("removals attempted %v, want [alice alice#ib-13]", core.removed)
	}
}
