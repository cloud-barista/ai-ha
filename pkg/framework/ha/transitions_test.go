package ha

import (
	"testing"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

// A group's history lists its switches in the order they were asked for, each
// with what was recorded as it started and the flow that carried it out. The
// fence a failover leaves names that failover, with the instance and method
// the operator recorded.
func TestTransitionsListTheGroupsSwitches(t *testing.T) {
	e := newFlowEnv(t)
	if trs, err := e.flows.Transitions(e.ctx, e.gs.GroupID); err != nil || len(trs) != 0 {
		t.Fatalf("before any switch: %+v, %v", trs, err)
	}
	oldP, oldS := e.gs.Primary.SystemID, e.gs.Standby.SystemID
	failover := e.afterFailover()

	fences, err := e.flows.Fences(e.ctx, e.gs.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if fr, ok := fences[oldP]; len(fences) != 1 || !ok || fr.FlowID != failover.FlowID || fr.Kind != FlowFailover ||
		fr.StartedAt == nil || fr.Instance != "i-0abc" || fr.Method != FenceStop {
		t.Errorf("fences = %+v, want only %s, fenced by failover %s", fences, oldP, failover.FlowID)
	}

	_, rejoin, err := e.flows.Rejoin(e.ctx, e.gs.Name, "cli", model.HAApproval{ApprovedBy: "night-shift"})
	if err != nil {
		t.Fatal(err)
	}
	trs, err := e.flows.Transitions(e.ctx, e.gs.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if len(trs) != 2 || trs[0].Flow.FlowID != failover.FlowID || trs[1].Flow.FlowID != rejoin.FlowID {
		t.Fatalf("transitions = %+v, want failover %s then rejoin %s", trs, failover.FlowID, rejoin.FlowID)
	}

	fo := trs[0]
	if f := fo.Flow; f.Kind != FlowFailover || f.Status != FlowCompleted || f.FinishedAt == nil ||
		f.RequestedBy != "cli" || len(f.Jobs) != 1 || f.Jobs[0].SystemID != oldS {
		t.Errorf("failover flow = %+v", f)
	}
	if r := fo.Transition; r.FromPrimary != oldP || r.ToPrimary != oldS || r.Approval != testApproval ||
		r.FencedSystemID != oldP || r.FencedInstance != "i-0abc" || r.FenceMethod != FenceStop ||
		r.FenceConfirmedAt == nil || !r.DataLossAccepted || r.LastSyncConfirmedAt == nil {
		t.Errorf("failover record = %+v, want the stop recorded, the loss accepted and a last sync", r)
	}

	rj := trs[1]
	if f := rj.Flow; f.Kind != FlowRejoin || f.Status != FlowRunning || f.Step != 1 || f.FinishedAt != nil ||
		len(f.Jobs) != 1 || f.Jobs[0].SystemID != oldS {
		t.Errorf("rejoin flow = %+v", f)
	}
	if r := rj.Transition; r.FromPrimary != oldS || r.ToPrimary != oldS ||
		r.Approval != (model.HAApproval{ApprovedBy: "night-shift"}) || r.FencedSystemID != "" ||
		r.FencedInstance != "" || r.FenceMethod != "" || r.FenceConfirmedAt != nil || r.DataLossAccepted {
		t.Errorf("rejoin record = %+v, want no stop and no loss", r)
	}
}
