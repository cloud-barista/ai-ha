package ha

import (
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

// The rules every flow shares, without a database.
func TestFlowConflict(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	bothPrimary := &model.HAReplicationStatus{Role: "Primary", PeerRole: "Primary", Connection: "Connected"}
	peerPrimary := &model.HAReplicationStatus{Role: "Secondary", PeerRole: "Primary", Connection: "Connected"}
	primary := &model.HAReplicationStatus{Role: "Primary", PeerRole: "Secondary", Connection: "Connected"}

	cases := []struct {
		name     string
		kind     FlowKind
		step     int
		system   string
		rep      *model.HAReplicationStatus
		recorded bool
		// stopped is the system the flow relies on being stopped.
		stopped string
		want    string
	}{
		{name: "both primary seen by the standby", kind: FlowSetup, step: 1, system: "s", rep: bothPrimary,
			recorded: true, want: "the standby (s) reports both itself and its peer Primary"},
		{name: "both primary during a teardown", kind: FlowTeardown, step: 2, system: "p", rep: bothPrimary,
			recorded: true, want: "both itself and its peer Primary"},
		{name: "the node being promoted sees its peer Primary", kind: FlowSetup, step: 2, system: "p", rep: peerPrimary,
			recorded: true, want: "the primary (p), which this operation promotes, reports its peer Primary"},
		// The standby of a setup's first step is not being promoted.
		{name: "a node no step promotes sees its peer Primary", kind: FlowSetup, step: 2, system: "s", rep: peerPrimary,
			recorded: true},
		{name: "before the step that promotes", kind: FlowSetup, step: 1, system: "p", rep: peerPrimary, recorded: true},
		{name: "the primary up as it should be", kind: FlowSetup, step: 2, system: "p", rep: primary, recorded: true},
		// Measured under another assignment, the report is not the node's
		// in its role, and its replication state is not judged.
		{name: "a report that was not recorded", kind: FlowSetup, step: 1, system: "s", rep: bothPrimary},
		{name: "unreadable", kind: FlowSetup, step: 2, system: "p", recorded: true,
			rep: &model.HAReplicationStatus{Role: "Primary", PeerRole: "Primary", Error: "drbdsetup: exit status 10"}},
		{name: "absent", kind: FlowSetup, step: 2, system: "p", recorded: true,
			rep: &model.HAReplicationStatus{ResourceAbsent: true}},
		{name: "no replication reported", kind: FlowSetup, step: 2, system: "p", recorded: true},
		{name: "not a node of the group", kind: FlowSetup, step: 1, system: "x", rep: bothPrimary, recorded: true},

		// A switchover: before the roles switch the primary is the only one
		// that may be Primary, after it the new primary (the group's roles
		// here are the ones in force at the step).
		{name: "switchover: the standby Primary while the primary steps down", kind: FlowSwitchover, step: 1,
			system: "s", rep: primary, recorded: true, want: "the standby (s) reports itself Primary"},
		{name: "switchover: the primary sees the standby Primary", kind: FlowSwitchover, step: 1,
			system: "p", rep: &model.HAReplicationStatus{Role: "Secondary", PeerRole: "Primary", Connection: "Connected"},
			recorded: true, want: "the primary (p) reports the standby Primary"},
		{name: "switchover: the primary stepping down", kind: FlowSwitchover, step: 1, system: "p", rep: primary, recorded: true},
		{name: "switchover: the standby sees the primary", kind: FlowSwitchover, step: 1, system: "s", rep: peerPrimary, recorded: true},
		{name: "switchover: the old primary Primary again", kind: FlowSwitchover, step: 2,
			system: "s", rep: primary, recorded: true, want: "the standby (s) reports itself Primary"},
		{name: "switchover: the node being promoted sees its peer Primary", kind: FlowSwitchover, step: 2,
			system: "p", rep: peerPrimary, recorded: true, want: "which this operation promotes, reports its peer Primary"},
		{name: "switchover: the new primary promoted", kind: FlowSwitchover, step: 2, system: "p", rep: primary, recorded: true},

		// A failover relies on the primary being stopped: that it reports at
		// all stops it, recorded or not. Its standby is Primary on its way to
		// serving, but never connected.
		{name: "failover: the fenced primary reports with no assignment", kind: FlowFailover, step: 1, system: "p",
			stopped: "p", want: "the primary (p), recorded as stopped, reported"},
		{name: "failover: the fenced primary reports under its role", kind: FlowFailover, step: 1, system: "p",
			stopped: "p", rep: primary, recorded: true, want: "recorded as stopped"},
		{name: "failover: the standby Primary on its way", kind: FlowFailover, step: 1, system: "s", stopped: "p",
			rep: isolatedAs("Primary"), recorded: true},
		{name: "failover: the standby still Secondary", kind: FlowFailover, step: 1, system: "s", stopped: "p",
			rep: isolatedAs("Secondary"), recorded: true},
		{name: "failover: the standby sees the link up", kind: FlowFailover, step: 1, system: "s", stopped: "p",
			rep:      &model.HAReplicationStatus{Role: "Secondary", PeerRole: "Secondary", Connection: "Connected"},
			recorded: true, want: "the standby (s), which this operation promotes, reports the link connected"},
		{name: "failover: the standby sees its peer Primary", kind: FlowFailover, step: 1, system: "s", stopped: "p",
			rep: peerPrimary, recorded: true, want: "which this operation promotes, reports its peer Primary"},

		// A resume beside a standby it sees connected.
		{name: "resume: the standby Primary", kind: FlowResume, step: 1, system: "s",
			rep: isolatedAs("Primary"), recorded: true, want: "the standby (s) reports itself Primary"},
		{name: "resume: the primary promoted, connected", kind: FlowResume, step: 1, system: "p", rep: primary, recorded: true},
		{name: "resume: the standby connected and Secondary", kind: FlowResume, step: 1, system: "s", rep: peerPrimary, recorded: true},
		// A resume beside a standby recorded as stopped.
		{name: "resume: the stopped standby reports", kind: FlowResume, step: 1, system: "s", stopped: "s",
			want: "the standby (s), recorded as stopped, reported"},
		{name: "resume: the primary sees the link up", kind: FlowResume, step: 1, system: "p", stopped: "s", rep: primary,
			recorded: true, want: "the primary (p), which this operation promotes, reports the link connected"},
		{name: "resume: the primary promoted alone", kind: FlowResume, step: 1, system: "p", stopped: "s",
			rep: isolatedAs("Primary"), recorded: true},

		// A rejoin relies on the primary staying Primary, and promotes nobody.
		{name: "rejoin: the fenced node Primary", kind: FlowRejoin, step: 2, system: "s",
			rep: isolatedAs("Primary"), recorded: true, want: "the standby (s) reports itself Primary"},
		{name: "rejoin: the primary Secondary", kind: FlowRejoin, step: 1, system: "p",
			rep: isolatedAs("Secondary"), recorded: true,
			want: "the primary (p) reports itself Secondary: the rejoin relies on it staying Primary"},
		{name: "rejoin: the primary's role unknown", kind: FlowRejoin, step: 2, system: "p",
			rep: &model.HAReplicationStatus{Connection: "Connecting"}, recorded: true, want: "reports itself unknown"},
		{name: "rejoin: the primary waiting", kind: FlowRejoin, step: 1, system: "p", rep: isolatedAs("Primary"), recorded: true},
		{name: "rejoin: the primary resynchronizing", kind: FlowRejoin, step: 2, system: "p", rep: resyncing("Primary"), recorded: true},
		{name: "rejoin: the fenced node catching up", kind: FlowRejoin, step: 2, system: "s", rep: resyncing("Secondary"), recorded: true},
		{name: "rejoin: the fenced node sees its peer Primary", kind: FlowRejoin, step: 2, system: "s", rep: peerPrimary, recorded: true},
		// A primary whose status could not be read says nothing of its role.
		{name: "rejoin: the primary unread", kind: FlowRejoin, step: 1, system: "p",
			rep: &model.HAReplicationStatus{Error: "drbdsetup timed out"}, recorded: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gs := decideGroup(now)
			f := Flow{FlowID: "f1", GroupID: gs.GroupID, Kind: tc.kind, Status: FlowRunning, Step: tc.step, Stopped: tc.stopped}
			got := flowConflict(f, gs, tc.system, model.AgentHealthReq{Replication: tc.rep}, tc.recorded)
			switch {
			case tc.want == "" && got != "":
				t.Fatalf("conflict %q, want none", got)
			case tc.want != "" && !strings.Contains(got, tc.want):
				t.Fatalf("conflict %q, want one mentioning %q", got, tc.want)
			}
		})
	}
}
