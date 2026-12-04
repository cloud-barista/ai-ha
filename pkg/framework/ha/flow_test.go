package ha

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/cloud-barista/ai-ha/pkg/framework/job"
)

// The rules of DecideFlow, without a database: when a step waits, fails or
// moves on.

func decideGroup(now time.Time) GroupStatus {
	return GroupStatus{
		Group: Group{GroupID: "g1", State: StateConfiguring,
			Resource: ResourceSpec{Name: "aiha-g1", Device: "/dev/drbd0", MountPoint: "/data", Port: 7789},
			Service:  ServiceSpec{Unit: "ai.service", Port: 8000}},
		Primary: Node{SystemID: "p", Role: RolePrimary, Address: "10.0.1.10", NodeID: 0, Disk: "/dev/disk/by-id/p"},
		Standby: Node{SystemID: "s", Role: RoleStandby, Address: "10.0.2.10", NodeID: 1, Disk: "/dev/disk/by-id/s"},
		Now:     now,
	}
}

// withReport has n report r, received at at and measured after an answer
// handed out a second before. The service is stopped.
func withReport(n Node, at time.Time, r *model.HAReplicationStatus) Node {
	token := at.Add(-time.Second)
	n.Report = &model.AgentHealthReq{Hostname: "host-" + n.SystemID, Replication: r, ObservedAfter: &token,
		Service: &model.HAUnitCheck{LoadState: "loaded", ActiveState: "inactive", SubState: "dead"}}
	n.ReceivedAt = &at
	return n
}

// withToken replaces the observation token of n's report.
func withToken(n Node, token *time.Time) Node {
	r := *n.Report
	r.ObservedAfter = token
	n.Report = &r
	return n
}

// withService replaces the service state of n's report.
func withService(n Node, u *model.HAUnitCheck) Node {
	r := *n.Report
	r.Service = u
	n.Report = &r
	return n
}

func stepJob(step int, system string, status job.Status, finished *time.Time, spec any, result any) StepJob {
	sj := StepJob{FlowJob: FlowJob{Step: step, SystemID: system, JobID: "j" + system}}
	sj.Job = job.Job{JobID: sj.JobID, SystemID: system, Status: status, FinishedAt: finished, Message: "boom"}
	if spec != nil {
		sj.Job.Spec, _ = json.Marshal(spec)
	}
	if result != nil {
		b, _ := json.Marshal(result)
		sj.Attempt = &job.Attempt{Result: b}
	}
	return sj
}

func TestDecideFlow(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	finished := now.Add(-30 * time.Second)
	long := now.Add(-5 * time.Minute)
	stale := 90 * time.Second
	secondary := &model.HAReplicationStatus{Role: "Secondary", Connection: "Connecting", Disk: "Inconsistent"}
	primary := &model.HAReplicationStatus{Role: "Primary", Connection: "Connected", Disk: "UpToDate"}
	unread := &model.HAReplicationStatus{Error: "drbdsetup: exit status 10"}
	absent := &model.HAReplicationStatus{ResourceAbsent: true}
	before := finished.Add(-time.Second)
	afterArrival := now.Add(time.Second)

	standbySpec := model.ReplicationSetupSpec{FlowID: "f", Step: 1, Resource: "aiha-g1",
		Self: model.ReplicationNode{Hostname: "host-s", NodeID: 1, Disk: "/dev/disk/by-id/s"},
		Peer: model.ReplicationNode{Hostname: "host-p", NodeID: 0, Disk: "/dev/disk/by-id/p"}}

	cases := []struct {
		name     string
		kind     FlowKind
		step     int
		prepare  func(*GroupStatus)
		sj       StepJob
		want     MoveKind
		wantText string
	}{
		{name: "job still queued", kind: FlowSetup, step: 1,
			sj: stepJob(1, "s", job.StatusQueued, nil, standbySpec, nil), want: MoveWait},
		{name: "job running", kind: FlowSetup, step: 1,
			sj: stepJob(1, "s", job.StatusRunning, nil, standbySpec, nil), want: MoveWait},
		{name: "job failed", kind: FlowSetup, step: 1,
			sj: stepJob(1, "s", job.StatusFailed, &finished, standbySpec, nil), want: MoveFail, wantText: "failed: boom"},
		{name: "job cancelled", kind: FlowTeardown, step: 1,
			sj: stepJob(1, "p", job.StatusCancelled, &finished, nil, nil), want: MoveFail},
		{name: "completed, no report since", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withReport(gs.Standby, finished.Add(-time.Second), secondary) },
			sj:      stepJob(1, "s", job.StatusCompleted, &finished, standbySpec, nil), want: MoveWait},
		{name: "completed, the node disagrees, still in time", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withReport(gs.Standby, now, unread) },
			sj:      stepJob(1, "s", job.StatusCompleted, &finished, standbySpec, nil), want: MoveWait},
		{name: "completed, the node never bore it out", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withReport(gs.Standby, now, unread) },
			sj:      stepJob(1, "s", job.StatusCompleted, &long, standbySpec, nil), want: MoveFail, wantText: "do not show"},
		{name: "standby borne out", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withReport(gs.Standby, now, secondary) },
			sj: stepJob(1, "s", job.StatusCompleted, &finished, standbySpec,
				model.ReplicationJobResult{DiskBytes: 8 << 30}), want: MoveNext},
		{name: "standby claiming to be primary", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withReport(gs.Standby, now, primary) },
			sj:      stepJob(1, "s", job.StatusCompleted, &long, standbySpec, nil), want: MoveFail},
		{name: "primary borne out", kind: FlowSetup, step: 2,
			prepare: func(gs *GroupStatus) { gs.Primary = withReport(gs.Primary, now, primary) },
			sj:      stepJob(2, "p", job.StatusCompleted, &finished, nil, nil), want: MoveComplete},
		{name: "primary down", kind: FlowTeardown, step: 1,
			prepare: func(gs *GroupStatus) { gs.Primary = withReport(gs.Primary, now, absent) },
			sj:      stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveNext},
		{name: "primary still up after teardown", kind: FlowTeardown, step: 1,
			prepare: func(gs *GroupStatus) { gs.Primary = withReport(gs.Primary, now, primary) },
			sj:      stepJob(1, "p", job.StatusCompleted, &long, nil, nil), want: MoveFail, wantText: "the resource absent"},
		{name: "standby down", kind: FlowTeardown, step: 2,
			prepare: func(gs *GroupStatus) { gs.Standby = withReport(gs.Standby, now, absent) },
			sj:      stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveComplete},

		// What counts as evidence.
		{name: "measured before the job ended, delivered after", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withToken(withReport(gs.Standby, now, secondary), &before) },
			sj:      stepJob(1, "s", job.StatusCompleted, &finished, standbySpec, nil), want: MoveWait},
		{name: "measured before, and the deadline passed", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) {
				early := long.Add(-time.Second)
				gs.Standby = withToken(withReport(gs.Standby, now, secondary), &early)
			},
			sj: stepJob(1, "s", job.StatusCompleted, &long, standbySpec, nil), want: MoveFail, wantText: "do not show"},
		{name: "a report without a token", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withToken(withReport(gs.Standby, now, secondary), nil) },
			sj:      stepJob(1, "s", job.StatusCompleted, &finished, standbySpec, nil), want: MoveWait},
		{name: "a token later than the report's arrival", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withToken(withReport(gs.Standby, now, secondary), &afterArrival) },
			sj:      stepJob(1, "s", job.StatusCompleted, &finished, standbySpec, nil), want: MoveWait},
		{name: "measured after the job but gone stale", kind: FlowSetup, step: 1,
			prepare: func(gs *GroupStatus) { gs.Standby = withReport(gs.Standby, long.Add(time.Minute), secondary) },
			sj:      stepJob(1, "s", job.StatusCompleted, &long, standbySpec, nil), want: MoveFail},
		{name: "evidence found after the deadline still counts", kind: FlowSetup, step: 2,
			prepare: func(gs *GroupStatus) { gs.Primary = withReport(gs.Primary, now, primary) },
			sj:      stepJob(2, "p", job.StatusCompleted, &long, nil, nil), want: MoveComplete},

		// Teardown is confirmed by an established absence, with the service
		// read as stopped.
		{name: "teardown: an unreadable status is not an absence", kind: FlowTeardown, step: 1,
			prepare: func(gs *GroupStatus) { gs.Primary = withReport(gs.Primary, now, unread) },
			sj:      stepJob(1, "p", job.StatusCompleted, &long, nil, nil), want: MoveFail},
		{name: "teardown: no replication status at all", kind: FlowTeardown, step: 2,
			prepare: func(gs *GroupStatus) { gs.Standby = withReport(gs.Standby, now, nil) },
			sj:      stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "teardown: absent, but the service runs", kind: FlowTeardown, step: 1,
			prepare: func(gs *GroupStatus) {
				gs.Primary = withService(withReport(gs.Primary, now, absent),
					&model.HAUnitCheck{LoadState: "loaded", ActiveState: "active", SubState: "running"})
			},
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "teardown: absent, the service unreadable", kind: FlowTeardown, step: 1,
			prepare: func(gs *GroupStatus) {
				gs.Primary = withService(withReport(gs.Primary, now, absent), &model.HAUnitCheck{Error: "timed out"})
			},
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "teardown: absent, the service failed", kind: FlowTeardown, step: 1,
			prepare: func(gs *GroupStatus) {
				gs.Primary = withService(withReport(gs.Primary, now, absent),
					&model.HAUnitCheck{LoadState: "loaded", ActiveState: "failed", SubState: "failed"})
			},
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveNext},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gs := decideGroup(now)
			if tc.prepare != nil {
				tc.prepare(&gs)
			}
			c := AdvanceContext{Group: gs, Flow: Flow{FlowID: "f", Kind: tc.kind, Step: tc.step}, Step: []StepJob{tc.sj}}
			mv, err := DecideFlow(c, stale, func() string { return "new-job" })
			if err != nil {
				t.Fatalf("DecideFlow: %v", err)
			}
			if mv.Kind != tc.want || !strings.Contains(mv.Message, tc.wantText) {
				t.Fatalf("move = %+v, want kind %d mentioning %q", mv, tc.want, tc.wantText)
			}

			switch {
			case mv.Kind == MoveComplete && tc.kind == FlowSetup && mv.To != StateSyncing,
				mv.Kind == MoveComplete && tc.kind == FlowTeardown && mv.To != StateRegistered:
				t.Errorf("completes to %s", mv.To)
			case mv.SwapRoles:
				t.Error("a setup or a teardown switched roles")
			case mv.Kind == MoveComplete && mv.Unfence != (tc.kind == FlowTeardown):
				// Only a completed teardown shows both nodes down, which is
				// what lifting a fence rests on.
				t.Errorf("unfence = %v at the end of a %s", mv.Unfence, tc.kind)
			case mv.Kind != MoveComplete && mv.Unfence:
				t.Error("a fence was lifted before the operation completed")
			case mv.Kind == MoveNext && tc.kind == FlowSetup:
				// The primary's job is the standby's turned around, with the
				// standby's disk size to check against.
				var spec model.ReplicationSetupSpec
				if err := json.Unmarshal(mv.Jobs[0].Spec, &spec); err != nil {
					t.Fatal(err)
				}
				if mv.Jobs[0].SystemID != "p" || mv.Jobs[0].Kind != job.KindReplicationSetup || spec.Step != 2 ||
					!spec.InitialPrimary || spec.Self.Hostname != "host-p" || spec.Peer.Hostname != "host-s" ||
					spec.PeerDiskBytes != 8<<30 {
					t.Errorf("next job = %+v / %+v", mv.Jobs[0], spec)
				}
			case mv.Kind == MoveNext && tc.kind == FlowTeardown:
				if mv.Jobs[0].SystemID != "s" || mv.Jobs[0].Kind != job.KindReplicationTeardown {
					t.Errorf("next job = %+v", mv.Jobs[0])
				}
			}
		})
	}
}

// A flow of a kind this release does not know is not judged by another
// kind's rules: a later release's operation would otherwise read as done.
func TestDecideFlowRefusesWhatItDoesNotKnow(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	finished := now.Add(-30 * time.Second)
	gs := decideGroup(now)
	gs.Primary = withReport(gs.Primary, now, &model.HAReplicationStatus{ResourceAbsent: true})
	for _, f := range []Flow{
		{FlowID: "f", Kind: "dissolve", Step: 1},
		{FlowID: "f", Kind: FlowTeardown, Step: 3},
		{FlowID: "f", Kind: FlowSwitchover, Step: 3},
	} {
		c := AdvanceContext{Group: gs, Flow: f,
			Step: []StepJob{stepJob(f.Step, "p", job.StatusCompleted, &finished, nil, nil)}}
		if mv, err := DecideFlow(c, 90*time.Second, func() string { return "x" }); err == nil {
			t.Errorf("%s step %d: move %+v, want an error", f.Kind, f.Step, mv)
		}
	}
}
