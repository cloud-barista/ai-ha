package ha

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/cloud-barista/ai-ha/pkg/framework/job"
)

// resyncing is a node's replication state while DRBD brings the standby up
// to date from the primary.
func resyncing(role string) *model.HAReplicationStatus {
	r := inSyncAs(role)
	oos := int64(4 << 20)
	r.OutOfSyncBytes = &oos
	if role == "Primary" {
		r.Sync, r.PeerDisk = "SyncSource", "Inconsistent"
	} else {
		r.Sync, r.Disk = "SyncTarget", "Inconsistent"
	}
	return r
}

func TestDecideRejoin(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	finished := now.Add(-30 * time.Second)
	long := now.Add(-5 * time.Minute)
	stale := 90 * time.Second
	// waiting has the primary report itself serving with the link as given.
	waiting := func(link string) func(*GroupStatus) {
		return func(gs *GroupStatus) {
			r := isolatedAs("Primary")
			r.Connection = link
			gs.Primary = serving(withReport(gs.Primary, now, r))
		}
	}
	// reports has the primary serve and both nodes report as given.
	reports := func(p, s *model.HAReplicationStatus) func(*GroupStatus) {
		return func(gs *GroupStatus) {
			gs.Primary = serving(withReport(gs.Primary, now, p))
			gs.Standby = withReport(gs.Standby, now, s)
		}
	}
	then := func(prepare func(*GroupStatus), edit func(*GroupStatus)) func(*GroupStatus) {
		return func(gs *GroupStatus) { prepare(gs); edit(gs) }
	}
	rejoined := reports(inSyncAs("Primary"), inSyncAs("Secondary"))
	towardsPrimary := inSyncAs("Primary")
	towardsPrimary.Sync = "SyncTarget"
	fromStandby := inSyncAs("Secondary")
	fromStandby.Sync = "SyncSource"

	cases := []struct {
		name     string
		prepare  func(*GroupStatus)
		sj       StepJob
		want     MoveKind
		wantText string
	}{
		{name: "survivor: running", prepare: waiting("StandAlone"),
			sj: stepJob(1, "p", job.StatusRunning, nil, nil, nil), want: MoveWait},
		{name: "survivor: failed", prepare: waiting("StandAlone"),
			sj: stepJob(1, "p", job.StatusFailed, &finished, nil, nil), want: MoveFail,
			wantText: "rejoin step 1 on the primary failed: boom"},
		{name: "survivor: waiting for its peer", prepare: waiting("Connecting"),
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveNext,
			wantText: "p waits for its peer; connecting s"},
		{name: "survivor: connected already", prepare: waiting("Connected"),
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveNext},
		{name: "survivor: still alone", prepare: waiting("StandAlone"),
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "survivor: never waiting", prepare: waiting("StandAlone"),
			sj: stepJob(1, "p", job.StatusCompleted, &long, nil, nil), want: MoveFail,
			wantText: "the link waiting for the peer or up"},
		{name: "survivor: measured before the job ended",
			prepare: then(waiting("Connecting"), func(gs *GroupStatus) {
				gs.Primary = withToken(gs.Primary, new(finished.Add(-time.Second)))
			}),
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "survivor: the service down",
			prepare: then(waiting("Connecting"), func(gs *GroupStatus) {
				gs.Primary = withService(gs.Primary, &model.HAUnitCheck{LoadState: "loaded", ActiveState: "failed"})
			}),
			sj: stepJob(1, "p", job.StatusCompleted, &long, nil, nil), want: MoveFail},

		{name: "victim: running", prepare: rejoined,
			sj: stepJob(2, "s", job.StatusRunning, nil, nil, nil), want: MoveWait},
		{name: "victim: did not connect", prepare: rejoined,
			sj: stepJob(2, "s", job.StatusFailed, &finished, nil, nil), want: MoveFail,
			wantText: "rejoin step 2 on the standby failed: boom"},
		{name: "victim: rejoined", prepare: rejoined,
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveComplete,
			wantText: "s rejoined as the standby, in sync with p"},
		{name: "victim: the primary measured before the job ended",
			prepare: then(rejoined, func(gs *GroupStatus) {
				gs.Primary = withToken(gs.Primary, new(finished.Add(-time.Second)))
			}),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "victim: the standby measured before the job ended",
			prepare: then(rejoined, func(gs *GroupStatus) {
				gs.Standby = withToken(gs.Standby, new(finished.Add(-time.Second)))
			}),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "victim: resynchronizing", prepare: reports(resyncing("Primary"), resyncing("Secondary")),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "victim: resynchronizing past the limit", prepare: reports(resyncing("Primary"), resyncing("Secondary")),
			sj: stepJob(2, "s", job.StatusCompleted, &long, nil, nil), want: MoveFail,
			wantText: "the primary Primary and the standby Secondary with the service stopped, connected and in sync"},
		// Either node's view of a resynchronization towards the primary
		// stops the rejoin at once, the standby still fenced.
		{name: "victim: the primary a target", prepare: reports(towardsPrimary, inSyncAs("Secondary")),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveFail,
			wantText: "the primary (p) reports itself SyncTarget: the resynchronization runs towards it; it stays fenced"},
		{name: "victim: the standby a source", prepare: reports(inSyncAs("Primary"), fromStandby),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveFail,
			wantText: "the standby (s) reports itself SyncSource: the resynchronization runs from it"},
		// A direction seen only before the job ended says nothing of this
		// connection.
		{name: "victim: an old view of the direction",
			prepare: then(reports(towardsPrimary, inSyncAs("Secondary")), func(gs *GroupStatus) {
				gs.Primary = withToken(gs.Primary, new(finished.Add(-time.Second)))
			}),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "victim: the service running on the fenced node",
			prepare: then(rejoined, func(gs *GroupStatus) {
				gs.Standby = withService(gs.Standby, &model.HAUnitCheck{LoadState: "loaded", ActiveState: "active"})
			}),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "victim: the service unread",
			prepare: then(rejoined, func(gs *GroupStatus) {
				gs.Standby = withService(gs.Standby, &model.HAUnitCheck{Error: "dbus timeout"})
			}),
			sj: stepJob(2, "s", job.StatusCompleted, &long, nil, nil), want: MoveFail},
		{name: "victim: the standby Primary", prepare: reports(inSyncAs("Primary"), inSyncAs("Primary")),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gs := decideGroup(now)
			gs.State = StateSwitching
			gs.Standby.Fenced = true
			tc.prepare(&gs)
			c := AdvanceContext{Group: gs, Flow: Flow{FlowID: "f", Kind: FlowRejoin, Step: tc.sj.Step}, Step: []StepJob{tc.sj}}
			mv, err := DecideFlow(c, stale, func() string { return "new-job" })
			if err != nil {
				t.Fatalf("DecideFlow: %v", err)
			}
			if mv.Kind != tc.want || !strings.Contains(mv.Message, tc.wantText) {
				t.Fatalf("move = %+v, want kind %d mentioning %q", mv, tc.want, tc.wantText)
			}
			if mv.SwapRoles {
				t.Error("a rejoin switched the roles")
			}
			if mv.Unfence != (mv.Kind == MoveComplete) {
				t.Errorf("unfence = %v on move %d", mv.Unfence, mv.Kind)
			}
			if mv.Kind == MoveComplete && mv.To != StateDegraded {
				t.Errorf("completes to %s, want degraded", mv.To)
			}
			if mv.Kind != MoveNext {
				if len(mv.Jobs) > 0 {
					t.Errorf("jobs %+v on move %d", mv.Jobs, mv.Kind)
				}
				return
			}
			if len(mv.Jobs) != 1 || mv.Jobs[0].SystemID != "s" || mv.Jobs[0].Kind != job.KindHARejoin {
				t.Fatalf("next jobs %+v, want one ha-rejoin on the standby", mv.Jobs)
			}
			var spec model.HARejoinSpec
			if err := json.Unmarshal(mv.Jobs[0].Spec, &spec); err != nil {
				t.Fatal(err)
			}
			want := model.HARejoinSpec{FlowID: "f", Step: 2, Resource: "aiha-g1", MountPoint: "/data",
				ServiceUnit: "ai.service", Side: model.HARejoinVictim}
			if spec != want {
				t.Errorf("victim spec = %+v, want %+v", spec, want)
			}
		})
	}
}

// afterFailover runs a failover to its end: the old primary is the fenced
// standby, the group degraded. The new primary serves alone, and the fenced
// node, started again without its service, reports as the standby.
func (e *flowEnv) afterFailover() Flow {
	e.t.Helper()
	e.protect()
	e.losePrimary()
	_, failover, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
	if err != nil {
		e.t.Fatal(err)
	}
	e.promoteOK(RoleStandby, failover.Jobs[0].JobID)
	e.switched()
	e.reportAs(RolePrimary, isolatedAs("Primary"), true)
	e.reportAs(RoleStandby, isolatedAs("Secondary"), false)
	if gs := e.group(); gs.State != StateDegraded || !gs.Standby.Fenced || gs.Standby.FencedByFlow != failover.FlowID {
		e.t.Fatalf("after the failover: %s, standby fenced=%v by %q", gs.State, gs.Standby.Fenced, gs.Standby.FencedByFlow)
	}
	return failover
}

// stepJobOf returns the job of a flow's step.
func stepJobOf(t *testing.T, f Flow, step int) FlowJob {
	t.Helper()
	for _, j := range f.Jobs {
		if j.Step == step {
			return j
		}
	}
	t.Fatalf("%s has no job for step %d: %+v", f.FlowID, step, f.Jobs)
	return FlowJob{}
}

func (e *flowEnv) rejoinSpecOf(jobID string) model.HARejoinSpec {
	e.t.Helper()
	j, _, err := job.NewPGStore(e.store.pool).Get(e.ctx, jobID)
	if err != nil {
		e.t.Fatal(err)
	}
	var spec model.HARejoinSpec
	if j.Kind != job.KindHARejoin || json.Unmarshal(j.Spec, &spec) != nil {
		e.t.Fatalf("job %s is a %s job with spec %s", jobID, j.Kind, j.Spec)
	}
	return spec
}

// survivorWaits runs a rejoin's first step: the primary's job, borne out by
// its reports, and the victim's job issued.
func (e *flowEnv) survivorWaits(rejoin Flow) FlowJob {
	e.t.Helper()
	e.runJob(RolePrimary, rejoin.Jobs[0].JobID, job.OutcomeCompleted,
		model.ReplicationJobResult{Role: "Primary", Disk: "UpToDate", Connection: "Connecting"})
	e.reportAs(RolePrimary, isolatedAs("Primary"), true)
	e.reportAs(RolePrimary, isolatedAs("Primary"), true)
	e.advance()
	f := e.latest()
	if f.FlowID != rejoin.FlowID || f.Status != FlowRunning || f.Step != 2 {
		e.t.Fatalf("after the survivor: %s %s step %d %q", f.FlowID, f.Status, f.Step, f.Message)
	}
	return stepJobOf(e.t, f, 2)
}

// The completion condition of rejoin, short of the real nodes: the
// primary waits, the fenced node connects and catches up, and its fence is
// lifted only once both nodes show the pair in sync. The evaluator then
// takes the group back to protected.
func TestRejoinBringsTheFencedNodeBack(t *testing.T) {
	e := newFlowEnv(t)
	e.afterFailover()
	p, s := e.gs.Primary.SystemID, e.gs.Standby.SystemID
	lastSync := e.group().LastSyncConfirmedAt
	seq := e.eventSeq()

	gs, rejoin, err := e.flows.Rejoin(e.ctx, e.gs.Name, "cli", testApproval)
	if err != nil {
		t.Fatal(err)
	}
	if gs.State != StateSwitching || rejoin.Kind != FlowRejoin || rejoin.Stopped != "" ||
		len(rejoin.Jobs) != 1 || rejoin.Jobs[0].SystemID != p {
		t.Fatalf("started %s relying on %q stopped, jobs %+v, group %s", rejoin.Kind, rejoin.Stopped, rejoin.Jobs, gs.State)
	}
	want := model.HARejoinSpec{FlowID: rejoin.FlowID, Step: 1, Resource: e.gs.Resource.Name, MountPoint: "/data",
		ServiceUnit: "ai.service", Side: model.HARejoinSurvivor}
	if spec := e.rejoinSpecOf(rejoin.Jobs[0].JobID); spec != want {
		t.Errorf("survivor job = %+v, want %+v", spec, want)
	}
	rec := e.transitionOf(rejoin.FlowID)
	if rec.from != p || rec.to != p || rec.approvedBy != "lead" || rec.fenced != "" || rec.loss ||
		(rec.lastSync == nil) != (lastSync == nil) || (lastSync != nil && !rec.lastSync.Equal(*lastSync)) {
		t.Errorf("record = %+v, want no fence, no loss and the last sync %v", rec, lastSync)
	}

	victim := e.survivorWaits(rejoin)
	if victim.SystemID != s {
		t.Fatalf("the victim's job is on %s, not the fenced standby %s", victim.SystemID, s)
	}
	want.Step, want.Side = 2, model.HARejoinVictim
	if spec := e.rejoinSpecOf(victim.JobID); spec != want {
		t.Errorf("victim job = %+v, want %+v", spec, want)
	}

	// Connected and catching up: the fence holds while it does. The fenced
	// node's reports do not stop a rejoin, which relies on nobody stopped.
	e.runJob(RoleStandby, victim.JobID, job.OutcomeCompleted,
		model.ReplicationJobResult{Role: "Secondary", Disk: "Inconsistent", Connection: "Connected"})
	for range 2 {
		e.reportAs(RolePrimary, resyncing("Primary"), true)
		e.reportAs(RoleStandby, resyncing("Secondary"), false)
	}
	e.advance()
	if f := e.latest(); f.Status != FlowRunning {
		t.Fatalf("flow = %s %q while resynchronizing", f.Status, f.Message)
	}
	if !e.group().Standby.Fenced {
		t.Fatal("the fence was lifted before the standby caught up")
	}

	e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	e.advance()
	f := e.latest()
	if f.Status != FlowCompleted || !strings.Contains(f.Message, s+" rejoined as the standby, in sync with "+p) {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	gs = e.group()
	if gs.State != StateDegraded || gs.Standby.Fenced || gs.Standby.FencedByFlow != "" || gs.Primary.SystemID != p {
		t.Fatalf("after: %s, primary %s, standby fenced=%v by %q", gs.State, gs.Primary.SystemID,
			gs.Standby.Fenced, gs.Standby.FencedByFlow)
	}
	if story, want := e.story(seq), []string{EventFlowStarted + ":rejoin", EventStateChanged + ":switching",
		EventNodeUnfenced + ":" + s, EventFlowEnded + ":completed", EventStateChanged + ":degraded"}; !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}

	e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	if s := e.state(); s != StateProtected {
		t.Errorf("the group is %s once rejoined, want protected", s)
	}
}

func TestRejoinStartRefusals(t *testing.T) {
	standbyReplication := func(field, value string) func(*flowEnv) {
		return func(e *flowEnv) {
			e.editReport(RoleStandby, `jsonb_set(report, '{replication,`+field+`}', '"`+value+`"')`)
		}
	}
	for _, tc := range []struct {
		name    string
		prepare func(*flowEnv)
		appr    model.HAApproval
		want    error
		text    string
	}{
		{name: "no approver", appr: model.HAApproval{Reason: "x"}, want: ErrInvalidRequest, text: "who approved"},
		{name: "not degraded", want: ErrWrongState, text: "rejoin starts from degraded",
			prepare: func(e *flowEnv) { e.setState(StateError) }},
		{name: "nobody fenced", want: ErrWrongState, text: "is not fenced, and only a fenced standby rejoins",
			prepare: func(e *flowEnv) {
				if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_nodes SET fenced = false, fenced_by_flow = NULL
 WHERE system_id = $1`, e.gs.Standby.SystemID); err != nil {
					e.t.Fatal(err)
				}
			}},
		{name: "the primary fenced", want: ErrWrongState, text: "the primary (sys-s-",
			prepare: func(e *flowEnv) {
				if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_nodes SET fenced = true, fenced_by_flow = 'earlier'
 WHERE system_id = $1`, e.gs.Primary.SystemID); err != nil {
					e.t.Fatal(err)
				}
			}},
		{name: "the fenced node silent", want: ErrNodeSilent, text: "the standby (sys-p-",
			prepare: func(e *flowEnv) { e.silence(RoleStandby, 5*time.Minute) }},
		{name: "the fenced node promoted by hand", want: ErrWrongState, text: "reports itself Primary: someone promoted it",
			prepare: standbyReplication("role", "Primary")},
		{name: "the fenced node's resource down", want: ErrWrongState, text: "start its resource without the service",
			prepare: func(e *flowEnv) {
				e.editReport(RoleStandby, `jsonb_set(report, '{replication}', '{"resourceAbsent": true}')`)
			}},
		{name: "the primary not Primary", want: ErrWrongState, text: "does not report itself Primary",
			prepare: func(e *flowEnv) {
				e.editReport(RolePrimary, `jsonb_set(report, '{replication,role}', '"Secondary"')`)
			}},
		{name: "the primary's service down", want: ErrWrongState, text: "does not report ai.service active",
			prepare: func(e *flowEnv) {
				e.editReport(RolePrimary, `jsonb_set(report, '{service,activeState}', '"failed"')`)
			}},
		{name: "the fenced node cannot rejoin", want: ErrAgentOutdated, text: "the standby (sys-p-",
			prepare: func(e *flowEnv) {
				e.editReport(RoleStandby, `jsonb_set(report, '{jobKinds}', '["ha-promote"]')`)
			}},
		{name: "the primary cannot rejoin", want: ErrAgentOutdated, text: "does not run ha-rejoin jobs",
			prepare: func(e *flowEnv) {
				e.editReport(RolePrimary, `jsonb_set(report, '{jobKinds}', '["ha-promote"]')`)
			}},
		{name: "a job running", want: ErrSystemBusy, text: "",
			prepare: func(e *flowEnv) {
				if _, err := job.NewPGStore(e.store.pool).Insert(e.ctx, job.NewJob{JobID: randomHex(e.t, 8),
					SystemID: e.gs.Standby.SystemID, Kind: job.KindBackup, Spec: json.RawMessage("{}")}, time.Hour); err != nil {
					e.t.Fatal(err)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFlowEnv(t)
			failover := e.afterFailover()
			if tc.prepare != nil {
				tc.prepare(e)
			}
			appr := tc.appr
			if appr == (model.HAApproval{}) {
				appr = testApproval
			}
			_, _, err := e.flows.Rejoin(e.ctx, e.gs.Name, "cli", appr)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("err = %v, want %v about %q", err, tc.want, tc.text)
			}
			if f := e.latest(); f.FlowID != failover.FlowID {
				t.Errorf("a refused rejoin left flow %s (%s)", f.FlowID, f.Kind)
			}
		})
	}
}

// A fenced node that does not connect keeps its fence and its data. Once the
// operator has resolved it and acknowledged, a rejoin asked again finds the
// link up and only confirms.
func TestARejoinThatDoesNotConnectKeepsTheFence(t *testing.T) {
	e := newFlowEnv(t)
	failover := e.afterFailover()
	_, rejoin, err := e.flows.Rejoin(e.ctx, e.gs.Name, "cli", testApproval)
	if err != nil {
		t.Fatal(err)
	}
	victim := e.survivorWaits(rejoin)
	e.runJob(RoleStandby, victim.JobID, job.OutcomeFailed,
		model.ReplicationJobResult{Role: "Secondary", Disk: "UpToDate", Connection: "StandAlone"})
	e.advance()
	f := e.latest()
	if f.Status != FlowFailed || !strings.Contains(f.Message, "rejoin step 2 on the standby failed") {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	gs := e.group()
	if gs.State != StateError || !gs.Standby.Fenced || gs.Standby.FencedByFlow != failover.FlowID {
		t.Fatalf("after: %s, standby fenced=%v by %q", gs.State, gs.Standby.Fenced, gs.Standby.FencedByFlow)
	}
	// A rejoin is not asked again over an error: it is acknowledged first.
	if _, _, err := e.flows.Rejoin(e.ctx, e.gs.Name, "cli", testApproval); !errors.Is(err, ErrWrongState) {
		t.Fatalf("rejoin over an error: %v", err)
	}

	// Resolved by hand: the fenced node connected and caught up.
	e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	if _, err := e.flows.Acknowledge(e.ctx, e.gs.Name, "op"); err != nil {
		t.Fatal(err)
	}
	if gs := e.group(); gs.State != StateDegraded || !gs.Standby.Fenced {
		t.Fatalf("acknowledged: %s, standby fenced=%v", gs.State, gs.Standby.Fenced)
	}
	_, again, err := e.flows.Rejoin(e.ctx, e.gs.Name, "cli", testApproval)
	if err != nil {
		t.Fatal(err)
	}
	e.runJob(RolePrimary, again.Jobs[0].JobID, job.OutcomeCompleted,
		model.ReplicationJobResult{Role: "Primary", Disk: "UpToDate", Connection: "Connected"})
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	e.advance()
	victim = stepJobOf(t, e.latest(), 2)
	e.runJob(RoleStandby, victim.JobID, job.OutcomeCompleted,
		model.ReplicationJobResult{Role: "Secondary", Disk: "UpToDate", Connection: "Connected"})
	for range 2 {
		e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
		e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	}
	e.advance()
	if f := e.latest(); f.FlowID != again.FlowID || f.Status != FlowCompleted {
		t.Fatalf("rejoin asked again: %s %s %q", f.FlowID, f.Status, f.Message)
	}
	if gs := e.group(); gs.Standby.Fenced {
		t.Error("still fenced after rejoining")
	}
}

// What keeps the fenced node from overwriting the primary is the primary
// staying Primary: a report that it is not stops the rejoin, and so does the
// fenced node reporting itself Primary.
func TestRejoinConflicts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		report func(*flowEnv)
		text   string
	}{
		{"the primary steps down", func(e *flowEnv) { e.reportAs(RolePrimary, isolatedAs("Secondary"), false) },
			"reports itself Secondary: the rejoin relies on it staying Primary"},
		{"the fenced node promoted", func(e *flowEnv) { e.reportAs(RoleStandby, isolatedAs("Primary"), false) },
			"reports itself Primary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFlowEnv(t)
			failover := e.afterFailover()
			_, rejoin, err := e.flows.Rejoin(e.ctx, e.gs.Name, "cli", testApproval)
			if err != nil {
				t.Fatal(err)
			}
			tc.report(e)
			f := e.latest()
			if f.FlowID != rejoin.FlowID || f.Status != FlowFailed || !strings.Contains(f.Message, tc.text) {
				t.Fatalf("flow = %s %q, want failed with %q", f.Status, f.Message, tc.text)
			}
			gs := e.group()
			if gs.State != StateError || !gs.Standby.Fenced || gs.Standby.FencedByFlow != failover.FlowID {
				t.Errorf("after: %s, standby fenced=%v by %q", gs.State, gs.Standby.Fenced, gs.Standby.FencedByFlow)
			}
			if s := e.jobStatus(rejoin.Jobs[0].JobID); s != job.StatusFailed {
				t.Errorf("the survivor's job, not started, is %s", s)
			}
		})
	}
}
