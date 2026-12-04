package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/cloud-barista/ai-ha/pkg/framework/ha"
	"github.com/cloud-barista/ai-ha/pkg/framework/job"
)

func TestPrintHATransition(t *testing.T) {
	started := time.Date(2026, 11, 30, 5, 12, 3, 0, time.UTC)
	ended := started.Add(6700 * time.Millisecond)
	lastSync := started.Add(-(3*time.Minute + 10*time.Second))

	tests := []struct {
		name       string
		tr         ha.TransitionRecord
		now        time.Time
		want       []string
		wantNoneOf []string
	}{
		{
			name: "failover",
			tr: ha.TransitionRecord{
				Transition: ha.Transition{FromPrimary: "sys-a", ToPrimary: "sys-b",
					Approval:       model.HAApproval{ApprovedBy: "lead", Reason: "primary down", IncidentID: "inc-42"},
					FencedSystemID: "sys-a", FencedInstance: "i-0abc", FenceMethod: ha.FenceStop,
					FenceConfirmedAt: &started, DataLossAccepted: true, LastSyncConfirmedAt: &lastSync},
				Flow: ha.Flow{FlowID: "f1", Kind: ha.FlowFailover, Status: ha.FlowCompleted, Step: 1,
					RequestedBy: "cli", Message: "sys-b now serves", StartedAt: started, FinishedAt: &ended,
					Jobs: []ha.FlowJob{{Step: 1, SystemID: "sys-b", JobID: "j1", Status: job.StatusCompleted}}},
			},
			now: ended.Add(time.Hour),
			want: []string{
				"failover f1: completed in 6.7s\n",
				"  Requested:  2026-11-30T05:12:03Z by cli\n",
				"  Approved:   by lead\n",
				"  Reason:     primary down\n",
				"  Incident:   inc-42\n",
				"  Primary:    sys-a -> sys-b\n",
				"  Stopped:    sys-a (i-0abc, stop), confirmed by lead at 2026-11-30T05:12:03Z\n",
				"  Data loss:  accepted\n",
				"  Last sync:  2026-11-30T05:08:53Z (3m10s before the request)\n",
				"  Ended:      2026-11-30T05:12:09Z\n",
				"  Message:    sys-b now serves\n",
				"  Jobs:       step 1  sys-b  job j1  completed\n",
			},
		},
		{
			// A resume beside a standby it sees records no stop: there is no
			// loss to accept either.
			name: "running resume",
			tr: ha.TransitionRecord{
				Transition: ha.Transition{FromPrimary: "sys-a", ToPrimary: "sys-a",
					Approval: model.HAApproval{ApprovedBy: "lead"}},
				Flow: ha.Flow{FlowID: "f2", Kind: ha.FlowResume, Status: ha.FlowRunning, Step: 1,
					RequestedBy: "cli", StartedAt: started,
					Jobs: []ha.FlowJob{{Step: 1, SystemID: "sys-a", JobID: "j2", Status: job.StatusRunning}}},
			},
			now: started.Add(12 * time.Second),
			want: []string{
				"resume f2: running at step 1, for 12s so far\n",
				"  Primary:    sys-a, unchanged\n",
				"  Last sync:  never observed before the request\n",
				"  Jobs:       step 1  sys-a  job j2  running\n",
			},
			wantNoneOf: []string{"Reason:", "Incident:", "Stopped:", "Data loss:", "Ended:", "Message:"},
		},
		{
			// Each later job lines up under the first.
			name: "failed switchover",
			tr: ha.TransitionRecord{
				Transition: ha.Transition{FromPrimary: "sys-a", ToPrimary: "sys-b",
					Approval: model.HAApproval{ApprovedBy: "lead"}, LastSyncConfirmedAt: &lastSync},
				Flow: ha.Flow{FlowID: "f3", Kind: ha.FlowSwitchover, Status: ha.FlowFailed, Step: 2,
					RequestedBy: "cli", StartedAt: started, FinishedAt: &ended,
					Jobs: []ha.FlowJob{
						{Step: 1, SystemID: "sys-a", JobID: "j3", Status: job.StatusCompleted},
						{Step: 2, SystemID: "sys-b", JobID: "j4", Status: job.StatusFailed, Message: "mount failed"},
					}},
			},
			now: ended,
			want: []string{
				"switchover f3: failed at step 2 after 6.7s\n",
				"  Jobs:       step 1  sys-a  job j3  completed\n" +
					"              step 2  sys-b  job j4  failed: mount failed\n",
			},
			wantNoneOf: []string{"Stopped:", "Data loss:"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			printHATransition(&out, tt.tr, tt.now)
			for _, want := range tt.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in:\n%s", want, out.String())
				}
			}
			for _, unwanted := range tt.wantNoneOf {
				if strings.Contains(out.String(), unwanted) {
					t.Errorf("unexpected %q in:\n%s", unwanted, out.String())
				}
			}
		})
	}
}

// A fenced node names the operation that recorded it stopped, with the
// instance and how; a node no longer fenced shows no such line even when a
// record was read for it.
func TestPrintHAGroupShowsWhatStandsBehindAFence(t *testing.T) {
	now := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
	fencedAt := now.Add(-12 * time.Minute)
	gs := ha.GroupStatus{
		Group:   ha.Group{GroupID: "g1", Name: "grp", State: ha.StateDegraded},
		Primary: ha.Node{SystemID: "sys-b", Role: ha.RolePrimary},
		Standby: ha.Node{SystemID: "sys-a", Role: ha.RoleStandby, Fenced: true, FencedByFlow: "f1"},
		Now:     now,
	}
	fences := map[string]ha.FenceRecord{"sys-a": {FlowID: "f1", Kind: ha.FlowFailover, StartedAt: &fencedAt,
		StopRecord: ha.StopRecord{Instance: "i-0abc", Method: ha.FenceStop}}}

	var out bytes.Buffer
	printHAGroup(&out, gs, nil, fences, ha.Timings{})
	want := "  Fenced:       by failover f1 (i-0abc, stop) at 2026-11-30T05:48:00Z (12m0s ago)\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("missing %q in:\n%s", want, out.String())
	}

	gs.Standby.Fenced = false
	out.Reset()
	printHAGroup(&out, gs, nil, fences, ha.Timings{})
	if strings.Contains(out.String(), "Fenced:") {
		t.Errorf("a fence line for a node no longer fenced:\n%s", out.String())
	}
}

// A rejoin whose step failed leaves the standby fenced: the status says to
// resolve a split-brain by hand, with the window in which a split-brain line
// is evidence. Other ends of a rejoin get no such help.
func TestPrintHAGroupGuidesAFailedRejoin(t *testing.T) {
	started := time.Date(2026, 11, 30, 5, 0, 0, 400_000_000, time.UTC)
	ended := time.Date(2026, 11, 30, 5, 1, 9, 600_000_000, time.UTC)
	group := func(fenced bool) ha.GroupStatus {
		return ha.GroupStatus{
			Group:   ha.Group{GroupID: "g1", Name: "grp", State: ha.StateError},
			Primary: ha.Node{SystemID: "sys-b", Role: ha.RolePrimary},
			Standby: ha.Node{SystemID: "sys-a", Role: ha.RoleStandby, Fenced: fenced, FencedByFlow: "f1"},
			Now:     ended.Add(time.Minute),
		}
	}
	rejoin := func(status ha.FlowStatus, second job.Status) ha.Flow {
		f := ha.Flow{FlowID: "r1", Kind: ha.FlowRejoin, Status: status, Step: 2, StartedAt: started,
			Jobs: []ha.FlowJob{
				{Step: 1, SystemID: "sys-b", JobID: "j1", Status: job.StatusCompleted},
				{Step: 2, SystemID: "sys-a", JobID: "j2", Status: second,
					Message: "sys-a did not connect (StandAlone); if the kernel log shows a split-brain, resolve it by hand and request rejoin again"},
			}}
		if status != ha.FlowRunning {
			f.FinishedAt = &ended
		}
		return f
	}
	const help = "If one is there, resolve it by hand, then run"

	var out bytes.Buffer
	f := rejoin(ha.FlowFailed, job.StatusFailed)
	printHAGroup(&out, group(true), &f, nil, ha.Timings{})
	for _, want := range []string{
		`journalctl -k -b --since "2026-11-30 05:00:00 UTC" --until "2026-11-30 05:01:10 UTC" | grep -i split-brain`,
		help,
		`"aiha-framework ha acknowledge grp" and "aiha-framework ha rejoin grp --approved-by <name>"`,
		"discard nothing",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}

	for _, c := range []struct {
		name   string
		fenced bool
		flow   ha.Flow
	}{
		{"completed", true, rejoin(ha.FlowCompleted, job.StatusCompleted)},
		{"running", true, rejoin(ha.FlowRunning, job.StatusRunning)},
		// Stopped by a conflict or by a confirmation that never came: no
		// step failed to connect.
		{"no step failed", true, rejoin(ha.FlowFailed, job.StatusCompleted)},
		{"cancelled step", true, rejoin(ha.FlowFailed, job.StatusCancelled)},
		{"fence lifted since", false, rejoin(ha.FlowFailed, job.StatusFailed)},
	} {
		out.Reset()
		printHAGroup(&out, group(c.fenced), &c.flow, nil, ha.Timings{})
		if strings.Contains(out.String(), help) {
			t.Errorf("%s: the split-brain help is shown:\n%s", c.name, out.String())
		}
	}
}
