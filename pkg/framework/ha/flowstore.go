package ha

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/framework/job"
	"github.com/jackc/pgx/v5"
)

const oneRunningFlow = "ha_flows_one_running"

// flowColumns is the column list every flow read shares.
const flowColumns = `flow_id, group_id, kind, status, step, message, requested_by,
                     started_at, updated_at, finished_at`

// lockGroupWhere selects one group by ID or name and locks it. Everything a
// flow does to a group happens under this lock, as an evaluation does, so
// that a flow, the evaluator and an acknowledgement take turns.
const lockGroupWhere = `WHERE g.group_id = $1 OR g.name = $1
 ORDER BY (g.group_id = $1) DESC LIMIT 1 FOR UPDATE OF g`

// StartFlow implements FlowStore. plan decides from the locked group what to
// start; its error is returned as is and nothing is written.
func (s *PGStore) StartFlow(ctx context.Context, idOrName string, plan func(StartContext) (FlowStart, error), ttl time.Duration) (GroupStatus, Flow, error) {
	var (
		gs   GroupStatus
		flow Flow
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		if gs, err = loadGroup(ctx, tx, lockGroupWhere, idOrName); err != nil {
			return err
		}
		c := StartContext{Group: gs}
		if c.Running, err = runningFlow(ctx, tx, gs.GroupID); err != nil {
			return err
		}
		if c.Active, err = job.ActiveTx(ctx, tx, []string{gs.Primary.SystemID, gs.Standby.SystemID}); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT replication_secret FROM ha_groups WHERE group_id = $1`,
			gs.GroupID).Scan(&c.SealedSecret); err != nil {
			return err
		}
		if c.Latest, err = latestFlow(ctx, tx, gs.GroupID); err != nil {
			return err
		}
		if c.LastJob, err = lastStepJob(ctx, tx, c.Latest); err != nil {
			return err
		}
		if c.Fences, err = fenceRecords(ctx, tx, gs.GroupID); err != nil {
			return err
		}

		start, err := plan(c)
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
INSERT INTO ha_flows (flow_id, group_id, kind, status, step, requested_by)
VALUES ($1, $2, $3, 'running', 1, $4)`,
			start.FlowID, gs.GroupID, string(start.Kind), nullable(start.RequestedBy)); err != nil {
			if isUniqueViolation(err, oneRunningFlow) {
				return ErrFlowInProgress
			}
			return err
		}
		if start.SealedSecret != nil {
			if _, err := tx.Exec(ctx, `UPDATE ha_groups SET replication_secret = $2 WHERE group_id = $1`,
				gs.GroupID, start.SealedSecret); err != nil {
				return err
			}
		}
		if start.Transition != nil {
			if err := recordTransition(ctx, tx, gs, start); err != nil {
				return err
			}
		}
		events := []NewEvent{{Kind: EventFlowStarted, To: string(start.Kind), Reasons: []Reason{{
			Code: "flow_started", Severity: VerdictOK,
			Message: fmt.Sprintf("%s %s requested by %s", start.Kind, start.FlowID, orUnknown(start.RequestedBy)),
		}}}}
		if start.Fence != "" {
			ev, err := fence(ctx, tx, gs, start)
			if err != nil {
				return err
			}
			events = append(events, ev)
		}
		if err := issueStep(ctx, tx, start.FlowID, 1, start.Jobs, start.RequestedBy, ttl); err != nil {
			return err
		}
		if err := transition(ctx, tx, &gs, start.To, nil, events...); err != nil {
			return err
		}
		flow, err = loadFlow(ctx, tx, start.FlowID)
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return GroupStatus{}, Flow{}, ErrGroupNotFound
	case err != nil:
		return GroupStatus{}, Flow{}, err
	}
	return gs, flow, nil
}

// RunningFlowIDs implements FlowStore.
func (s *PGStore) RunningFlowIDs(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT flow_id FROM ha_flows WHERE status = 'running' ORDER BY started_at, flow_id`)
	if err != nil {
		return nil, fmt.Errorf("list running HA operations: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list running HA operations: %w", err)
	}
	return ids, nil
}

// RunningFlowID implements FlowStore.
func (s *PGStore) RunningFlowID(ctx context.Context, groupID string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx,
		`SELECT flow_id FROM ha_flows WHERE group_id = $1 AND status = 'running'`, groupID).Scan(&id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("find the running HA operation of group %s: %w", groupID, err)
	}
	return id, nil
}

// AdvanceFlow implements FlowStore. A flow that is no longer running, as when
// another server's tick got there first, is left alone.
func (s *PGStore) AdvanceFlow(ctx context.Context, flowID string, decide func(AdvanceContext) (FlowMove, error), ttl time.Duration) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var groupID string
		if err := tx.QueryRow(ctx, `SELECT group_id FROM ha_flows WHERE flow_id = $1`, flowID).Scan(&groupID); err != nil {
			return err
		}
		gs, err := loadGroup(ctx, tx, `WHERE g.group_id = $1 FOR UPDATE OF g`, groupID)
		if err != nil {
			return err
		}
		flow, err := loadFlow(ctx, tx, flowID)
		if err != nil {
			return err
		}
		if flow.Status != FlowRunning {
			return nil
		}

		c := AdvanceContext{Group: gs, Flow: flow}
		for _, fj := range flow.Jobs {
			if fj.Step != flow.Step {
				continue
			}
			j, a, err := job.GetTx(ctx, tx, fj.JobID)
			if err != nil {
				return err
			}
			c.Step = append(c.Step, StepJob{FlowJob: fj, Job: j, Attempt: a})
		}

		mv, err := decide(c)
		if err != nil {
			return err
		}
		if (mv.SwapRoles || mv.Unfence) && mv.Kind != MoveNext && mv.Kind != MoveComplete {
			return fmt.Errorf("move %d for HA operation %s cannot switch roles or lift a fence", mv.Kind, flowID)
		}
		// The roles switch, and fences lift, in the transaction that moves
		// the flow on: if either fails, neither happens.
		var events []NewEvent
		if mv.SwapRoles {
			ev, err := swapRoles(ctx, tx, gs)
			if err != nil {
				return err
			}
			events = append(events, ev)
		}
		if mv.Unfence {
			evs, err := unfence(ctx, tx, gs, flow)
			if err != nil {
				return err
			}
			events = append(events, evs...)
		}
		switch mv.Kind {
		case MoveWait:
			return nil
		case MoveNext:
			if err := issueStep(ctx, tx, flowID, flow.Step+1, mv.Jobs, flow.RequestedBy, ttl); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
UPDATE ha_flows SET step = step + 1, message = $2, updated_at = now() WHERE flow_id = $1`,
				flowID, nullable(mv.Message)); err != nil {
				return err
			}
			if len(events) == 0 {
				return nil
			}
			return transition(ctx, tx, &gs, gs.State, nil, events...)
		case MoveComplete:
			return endFlow(ctx, tx, &gs, flow, FlowCompleted, mv.Message, mv.To, events...)
		case MoveFail:
			return endFlow(ctx, tx, &gs, flow, FlowFailed, mv.Message, StateError)
		default:
			return fmt.Errorf("unknown move %d for HA operation %s", mv.Kind, flowID)
		}
	})
	if err != nil {
		return fmt.Errorf("advance HA operation %s: %w", flowID, err)
	}
	return nil
}

// endFlow ends a flow and moves its group to to, recording events before the
// flow's end.
//
// Jobs of the flow that have not ended are stopped with it, in the same
// transaction (job.CancelTx). One that has not started is ended: left queued,
// an agent would claim it and be refused, over and over. One that is running
// is asked to stop, and the flow's message says so: until it ends, nothing
// else can start on the group.
func endFlow(ctx context.Context, tx pgx.Tx, gs *GroupStatus, flow Flow, status FlowStatus, message string, to State, events ...NewEvent) error {
	for _, fj := range flow.Jobs {
		// An ended job cannot start again, so the status read with the flow
		// is enough to pass it over.
		if fj.Status.Terminal() {
			continue
		}
		running, err := job.CancelTx(ctx, tx, fj.JobID,
			fmt.Sprintf("Not run: the HA operation it belonged to %s", status))
		if err != nil {
			return err
		}
		if running {
			message += fmt.Sprintf("; job %s was running when the operation stopped", fj.JobID)
		}
	}
	if _, err := tx.Exec(ctx, `
UPDATE ha_flows SET status = $2, message = $3, updated_at = now(), finished_at = now() WHERE flow_id = $1`,
		flow.FlowID, string(status), nullable(message)); err != nil {
		return err
	}
	severity := VerdictOK
	if status == FlowFailed {
		severity = VerdictError
	}
	events = append(events, NewEvent{
		Kind: EventFlowEnded, From: string(flow.Kind), To: string(status),
		Reasons: []Reason{{Code: "flow_" + string(status), Severity: severity, Message: message}},
	})
	return transition(ctx, tx, gs, to, nil, events...)
}

// stopFlow fails a running flow on a conflict a report showed, inside the
// report's transaction, with the group locked.
func stopFlow(ctx context.Context, tx pgx.Tx, gs *GroupStatus, flow Flow, systemID, why string) error {
	n, _ := nodeOf(*gs, systemID)
	return endFlow(ctx, tx, gs, flow, FlowFailed, "Stopped: "+why, StateError, NewEvent{
		Kind: EventFlowConflict, From: string(flow.Kind), To: flow.FlowID,
		Reasons: []Reason{{Code: EventFlowConflict, Severity: VerdictError, Node: n.Role, Message: why}},
	})
}

// swapRolesSQL exchanges the two nodes' roles in one statement, which the
// deferrable (group_id, role) constraint allows. The reports are cleared with
// it: they were measured under the old roles, and judged against the new ones
// they would read as faults. What belongs to the system stays with it: its
// disk, its address, its number within the resource, its fence and its
// contact.
const swapRolesSQL = `
UPDATE ha_nodes
   SET role = CASE role WHEN 'primary' THEN 'standby' ELSE 'primary' END,
       report = NULL, report_collected_at = NULL, report_received_at = NULL
 WHERE group_id = $1`

// swapRoles switches the locked group's roles. gs is the group as it was
// before. The conditions timed against the old primary are cleared too: they
// were about the node that is now the standby.
func swapRoles(ctx context.Context, tx pgx.Tx, gs GroupStatus) (NewEvent, error) {
	tag, err := tx.Exec(ctx, swapRolesSQL, gs.GroupID)
	if err != nil {
		return NewEvent{}, fmt.Errorf("switch the roles of group %s: %w", gs.GroupID, err)
	}
	if n := tag.RowsAffected(); n != 2 {
		return NewEvent{}, fmt.Errorf("switch the roles of group %s: %d nodes changed, not 2", gs.GroupID, n)
	}
	if _, err := tx.Exec(ctx, `
UPDATE ha_groups SET link_down_since = NULL, primary_failing_since = NULL WHERE group_id = $1`, gs.GroupID); err != nil {
		return NewEvent{}, fmt.Errorf("switch the roles of group %s: %w", gs.GroupID, err)
	}
	return NewEvent{
		Kind: EventRoleChanged, From: gs.Primary.SystemID, To: gs.Standby.SystemID,
		Reasons: []Reason{{Code: EventRoleChanged, Severity: VerdictOK, Message: fmt.Sprintf(
			"%s is now the primary and %s the standby", gs.Standby.SystemID, gs.Primary.SystemID)}},
	}, nil
}

// fence marks the node a flow records as stopped, as the flow starts.
func fence(ctx context.Context, tx pgx.Tx, gs GroupStatus, start FlowStart) (NewEvent, error) {
	tag, err := tx.Exec(ctx, `
UPDATE ha_nodes SET fenced = true, fenced_by_flow = $3 WHERE group_id = $1 AND system_id = $2`,
		gs.GroupID, start.Fence, start.FlowID)
	if err != nil {
		return NewEvent{}, fmt.Errorf("fence %s: %w", start.Fence, err)
	}
	if tag.RowsAffected() != 1 {
		return NewEvent{}, fmt.Errorf("fence %s: it is not a node of group %s", start.Fence, gs.GroupID)
	}
	return NewEvent{
		Kind: EventNodeFenced, To: start.Fence,
		Reasons: []Reason{{Code: EventNodeFenced, Severity: VerdictOK, Message: fmt.Sprintf(
			"%s is recorded as stopped by %s %s", start.Fence, start.Kind, start.FlowID)}},
	}, nil
}

// unfence lifts every fence of the locked group, once a flow has shown that
// no node is fenced for a reason that still holds.
func unfence(ctx context.Context, tx pgx.Tx, gs GroupStatus, flow Flow) ([]NewEvent, error) {
	rows, err := tx.Query(ctx, `
UPDATE ha_nodes SET fenced = false, fenced_by_flow = NULL WHERE group_id = $1 AND fenced
RETURNING system_id`, gs.GroupID)
	if err != nil {
		return nil, fmt.Errorf("lift the fences of group %s: %w", gs.GroupID, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("lift the fences of group %s: %w", gs.GroupID, err)
	}
	events := make([]NewEvent, 0, len(ids))
	for _, id := range ids {
		events = append(events, NewEvent{
			Kind: EventNodeUnfenced, To: id,
			Reasons: []Reason{{Code: EventNodeUnfenced, Severity: VerdictOK, Message: fmt.Sprintf(
				"%s is no longer fenced: %s %s completed", id, flow.Kind, flow.FlowID)}},
		})
	}
	return events, nil
}

// insertTransitionSQL records a switch's audit facts with its flow.
const insertTransitionSQL = `
INSERT INTO ha_transitions (flow_id, group_id, kind, from_primary, to_primary, approved_by, reason, incident_id,
                            fenced_system_id, fenced_instance, fence_method, fence_confirmed_at,
                            data_loss_accepted, last_sync_confirmed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`

// recordTransition writes start's transition record.
func recordTransition(ctx context.Context, tx pgx.Tx, gs GroupStatus, start FlowStart) error {
	t := start.Transition
	if _, err := tx.Exec(ctx, insertTransitionSQL,
		start.FlowID, gs.GroupID, string(start.Kind), t.FromPrimary, t.ToPrimary, t.Approval.ApprovedBy,
		nullable(t.Approval.Reason), nullable(t.Approval.IncidentID),
		nullable(t.FencedSystemID), nullable(t.FencedInstance), nullable(t.FenceMethod), t.FenceConfirmedAt,
		t.DataLossAccepted, t.LastSyncConfirmedAt); err != nil {
		return fmt.Errorf("record the transition of %s: %w", start.FlowID, err)
	}
	return nil
}

// FlowOfJob implements FlowStore. It returns errNoFlow for a job that is no
// flow's.
func (s *PGStore) FlowOfJob(ctx context.Context, jobID string) (FlowRef, error) {
	var (
		ref          FlowRef
		kind, status string
	)
	err := s.pool.QueryRow(ctx, `
SELECT f.flow_id, f.group_id, f.kind, f.status, f.step, fj.step, g.replication_secret
  FROM ha_flow_jobs fj
  JOIN ha_flows f ON f.flow_id = fj.flow_id
  JOIN ha_groups g ON g.group_id = f.group_id
 WHERE fj.job_id = $1`, jobID).Scan(&ref.FlowID, &ref.GroupID, &kind, &status, &ref.Step, &ref.JobStep, &ref.SealedSecret)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return FlowRef{}, errNoFlow
	case err != nil:
		return FlowRef{}, fmt.Errorf("find the HA operation of job %s: %w", jobID, err)
	}
	ref.Kind, ref.Status = FlowKind(kind), FlowStatus(status)
	return ref, nil
}

// SystemInFlow implements FlowStore.
func (s *PGStore) SystemInFlow(ctx context.Context, systemID string) (bool, error) {
	var in bool
	err := s.pool.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM ha_flows f JOIN ha_nodes n ON n.group_id = f.group_id
                WHERE n.system_id = $1 AND f.status = 'running')`, systemID).Scan(&in)
	if err != nil {
		return false, fmt.Errorf("check for an HA operation on system %s: %w", systemID, err)
	}
	return in, nil
}

// Acknowledge implements FlowStore. decide's error is returned as is and
// nothing is written.
func (s *PGStore) Acknowledge(ctx context.Context, idOrName string, decide func(AckContext) (State, error), by string) (GroupStatus, error) {
	var gs GroupStatus
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		if gs, err = loadGroup(ctx, tx, lockGroupWhere, idOrName); err != nil {
			return err
		}
		c := AckContext{Group: gs}
		if c.Latest, err = latestFlow(ctx, tx, gs.GroupID); err != nil {
			return err
		}
		if c.LastJob, err = lastStepJob(ctx, tx, c.Latest); err != nil {
			return err
		}
		if c.Active, err = job.ActiveTx(ctx, tx, []string{gs.Primary.SystemID, gs.Standby.SystemID}); err != nil {
			return err
		}
		to, err := decide(c)
		if err != nil {
			return err
		}
		return transition(ctx, tx, &gs, to, []Reason{{
			Code: "acknowledged", Severity: VerdictOK, Message: "Error acknowledged by " + orUnknown(by),
		}})
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return GroupStatus{}, ErrGroupNotFound
	case err != nil:
		return GroupStatus{}, err
	}
	return gs, nil
}

// LatestFlow implements FlowStore.
func (s *PGStore) LatestFlow(ctx context.Context, groupID string) (*Flow, error) {
	var out *Flow
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = latestFlow(ctx, tx, groupID)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read the latest HA operation of group %s: %w", groupID, err)
	}
	return out, nil
}

// transitionsSQL reads a group's switch records in the order their flows
// started.
const transitionsSQL = `
SELECT t.flow_id, t.from_primary, t.to_primary, t.approved_by, t.reason, t.incident_id,
       t.fenced_system_id, t.fenced_instance, t.fence_method, t.fence_confirmed_at,
       t.data_loss_accepted, t.last_sync_confirmed_at
  FROM ha_transitions t JOIN ha_flows f ON f.flow_id = t.flow_id
 WHERE t.group_id = $1
 ORDER BY f.started_at, f.flow_id`

// Transitions implements FlowStore.
func (s *PGStore) Transitions(ctx context.Context, groupID string) ([]TransitionRecord, error) {
	var out []TransitionRecord
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, transitionsSQL, groupID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (TransitionRecord, error) {
			var (
				tr                                         TransitionRecord
				reason, incident, fenced, instance, method *string
			)
			t := &tr.Transition
			if err := row.Scan(&tr.Flow.FlowID, &t.FromPrimary, &t.ToPrimary, &t.Approval.ApprovedBy, &reason,
				&incident, &fenced, &instance, &method, &t.FenceConfirmedAt, &t.DataLossAccepted,
				&t.LastSyncConfirmedAt); err != nil {
				return TransitionRecord{}, err
			}
			t.Approval.Reason, t.Approval.IncidentID = deref(reason), deref(incident)
			t.FencedSystemID, t.FencedInstance, t.FenceMethod = deref(fenced), deref(instance), deref(method)
			t.FenceConfirmedAt, t.LastSyncConfirmedAt = utc(t.FenceConfirmedAt), utc(t.LastSyncConfirmedAt)
			return tr, nil
		})
		if err != nil {
			return err
		}
		for i := range out {
			if out[i].Flow, err = loadFlow(ctx, tx, out[i].Flow.FlowID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the transitions of group %s: %w", groupID, err)
	}
	return out, nil
}

// Fences implements FlowStore.
func (s *PGStore) Fences(ctx context.Context, groupID string) (map[string]FenceRecord, error) {
	var out map[string]FenceRecord
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = fenceRecords(ctx, tx, groupID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// issueStep creates a step's jobs and records them as the step's.
func issueStep(ctx context.Context, tx pgx.Tx, flowID string, step int, jobs []PlannedJob, requestedBy string, ttl time.Duration) error {
	for _, pj := range jobs {
		if _, err := job.InsertTx(ctx, tx, job.NewJob{
			JobID: pj.JobID, SystemID: pj.SystemID, Kind: pj.Kind, Spec: pj.Spec, RequestedBy: requestedBy,
		}, ttl); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO ha_flow_jobs (flow_id, step, system_id, job_id) VALUES ($1, $2, $3, $4)`,
			flowID, step, pj.SystemID, pj.JobID); err != nil {
			return err
		}
	}
	return nil
}

// transition moves the locked group to state to and records the events,
// numbered after the group's last, followed by the state change, with
// reasons, when the state does change. Like apply, it is conditioned on the
// state the caller read under the lock.
func transition(ctx context.Context, tx pgx.Tx, gs *GroupStatus, to State, reasons []Reason, events ...NewEvent) error {
	if to != gs.State {
		events = append(events, NewEvent{Kind: EventStateChanged, From: string(gs.State), To: string(to), Reasons: reasons})
	}
	var lastSeq int64
	err := tx.QueryRow(ctx, `
UPDATE ha_groups SET state = $3, event_seq = event_seq + $4, updated_at = now()
 WHERE group_id = $1 AND state = $2
RETURNING event_seq`, gs.GroupID, string(gs.State), string(to), len(events)).Scan(&lastSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("group %s left state %s while it was locked", gs.GroupID, gs.State)
	}
	if err != nil {
		return err
	}
	seq := lastSeq - int64(len(events))
	for _, e := range events {
		seq++
		encoded, err := encodeReasons(e.Reasons)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO ha_events (group_id, seq, kind, from_value, to_value, reasons)
VALUES ($1, $2, $3, $4, $5, $6)`,
			gs.GroupID, seq, e.Kind, nullable(e.From), nullable(e.To), encoded); err != nil {
			return err
		}
	}
	gs.State, gs.EventSeq = to, lastSeq
	return nil
}

// lastStepJob returns the job of f's last step as the queue has it, nil when f
// is nil or has no job.
func lastStepJob(ctx context.Context, tx pgx.Tx, f *Flow) (*StepJob, error) {
	if f == nil || len(f.Jobs) == 0 {
		return nil, nil
	}
	last := f.Jobs[len(f.Jobs)-1]
	j, a, err := job.GetTx(ctx, tx, last.JobID)
	if err != nil {
		return nil, err
	}
	return &StepJob{FlowJob: last, Job: j, Attempt: a}, nil
}

// fenceRecordsSQL reads what stands behind each fence of a group: the flow
// that recorded the node stopped, and that flow's transition record.
const fenceRecordsSQL = `
SELECT n.system_id, n.fenced_by_flow, COALESCE(f.kind, ''), f.started_at,
       COALESCE(t.fenced_instance, ''), COALESCE(t.fence_method, '')
  FROM ha_nodes n
  LEFT JOIN ha_flows f ON f.flow_id = n.fenced_by_flow
  LEFT JOIN ha_transitions t ON t.flow_id = n.fenced_by_flow
 WHERE n.group_id = $1 AND n.fenced AND n.fenced_by_flow IS NOT NULL`

// fenceRecords returns the records behind the group's fences, by system.
func fenceRecords(ctx context.Context, tx pgx.Tx, groupID string) (map[string]FenceRecord, error) {
	rows, err := tx.Query(ctx, fenceRecordsSQL, groupID)
	if err != nil {
		return nil, fmt.Errorf("read the fences of group %s: %w", groupID, err)
	}
	out := map[string]FenceRecord{}
	var (
		systemID, kind string
		fr             FenceRecord
	)
	if _, err := pgx.ForEachRow(rows, []any{&systemID, &fr.FlowID, &kind, &fr.StartedAt, &fr.Instance, &fr.Method}, func() error {
		rec := fr
		rec.Kind, rec.StartedAt = FlowKind(kind), utc(fr.StartedAt)
		out[systemID] = rec
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the fences of group %s: %w", groupID, err)
	}
	return out, nil
}

// runningFlow returns the group's running flow, nil if none.
func runningFlow(ctx context.Context, tx pgx.Tx, groupID string) (*Flow, error) {
	return oneFlow(ctx, tx, `WHERE group_id = $1 AND status = 'running'`, groupID)
}

// latestFlow returns the group's most recent flow, nil if none.
func latestFlow(ctx context.Context, tx pgx.Tx, groupID string) (*Flow, error) {
	return oneFlow(ctx, tx, `WHERE group_id = $1 ORDER BY started_at DESC, flow_id DESC LIMIT 1`, groupID)
}

func oneFlow(ctx context.Context, tx pgx.Tx, where string, args ...any) (*Flow, error) {
	var flowID string
	err := tx.QueryRow(ctx, `SELECT flow_id FROM ha_flows `+where, args...).Scan(&flowID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f, err := loadFlow(ctx, tx, flowID)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// loadFlow reads a flow and the jobs of its steps.
func loadFlow(ctx context.Context, tx pgx.Tx, flowID string) (Flow, error) {
	var (
		f                    Flow
		kind, status         string
		message, requestedBy *string
	)
	// The system the flow relies on being stopped is its transition's to
	// say: a failover asked again records it as the first one did, though it
	// leaves the fence to that one.
	err := tx.QueryRow(ctx, `SELECT `+flowColumns+`,
       COALESCE((SELECT fenced_system_id FROM ha_transitions t WHERE t.flow_id = ha_flows.flow_id), '')
  FROM ha_flows WHERE flow_id = $1`, flowID).Scan(
		&f.FlowID, &f.GroupID, &kind, &status, &f.Step, &message, &requestedBy,
		&f.StartedAt, &f.UpdatedAt, &f.FinishedAt, &f.Stopped)
	if err != nil {
		return Flow{}, err
	}
	f.Kind, f.Status = FlowKind(kind), FlowStatus(status)
	f.Message, f.RequestedBy = deref(message), deref(requestedBy)
	f.StartedAt, f.UpdatedAt, f.FinishedAt = f.StartedAt.UTC(), f.UpdatedAt.UTC(), utc(f.FinishedAt)

	rows, err := tx.Query(ctx, `
SELECT fj.step, fj.system_id, fj.job_id, j.status, COALESCE(j.message, '')
  FROM ha_flow_jobs fj JOIN jobs j ON j.job_id = fj.job_id
 WHERE fj.flow_id = $1
 ORDER BY fj.step, fj.system_id`, flowID)
	if err != nil {
		return Flow{}, err
	}
	f.Jobs, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (FlowJob, error) {
		var (
			fj     FlowJob
			status string
		)
		if err := row.Scan(&fj.Step, &fj.SystemID, &fj.JobID, &status, &fj.Message); err != nil {
			return FlowJob{}, err
		}
		fj.Status = job.Status(status)
		return fj, nil
	})
	if err != nil {
		return Flow{}, err
	}
	return f, nil
}

// Compile-time check that PGStore keeps the flows too.
var _ FlowStore = (*PGStore)(nil)
