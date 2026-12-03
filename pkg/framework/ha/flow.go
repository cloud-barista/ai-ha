package ha

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/cloud-barista/ai-ha/pkg/framework/job"
)

// An HA flow is an operation on a group that the framework carries out as a
// sequence of jobs:
//
//   - A group runs one flow at a time.
//   - A step and its jobs are written in one transaction, and a step's job is
//     keyed by the flow, the step and the system, so that a restart never
//     issues a step twice.
//   - The next step is issued only after the step's job completed and the
//     node's own reports agree with it. Jobs on different nodes are not
//     ordered by the queue, so "the job said so" is not enough.
//   - A job that fails, or that completes without the node bearing it out,
//     stops the flow and puts the group in error. Nothing is retried: an
//     operator looks, acknowledges and asks again.
//   - A job whose flow has moved on is refused before it starts (job.Flows).

// FlowKind is what a flow does.
type FlowKind string

const (
	// FlowSetup configures replication: the standby first, then the primary,
	// which is promoted, formatted and starts the service.
	FlowSetup FlowKind = "setup"
	// FlowTeardown removes it: the primary first, which stops the service,
	// then the standby. The data and the metadata stay on the disks.
	FlowTeardown FlowKind = "teardown"
	// FlowSwitchover switches roles as planned: the primary stops the service
	// and steps down once the standby holds every write, the roles switch,
	// and the new primary is promoted and starts it.
	FlowSwitchover FlowKind = "switchover"
	// FlowFailover promotes the standby of a primary an operator recorded as
	// stopped, and switches the roles once it serves. The old primary stays
	// fenced.
	FlowFailover FlowKind = "failover"
	// FlowResume promotes the primary again, as after a reboot or a service
	// that stopped, without switching roles.
	FlowResume FlowKind = "resume"
	// FlowRejoin brings a fenced standby back by an ordinary connection: the
	// primary waits for it, then it connects, and its fence is lifted once
	// both nodes show the pair in sync.
	FlowRejoin FlowKind = "rejoin"
)

// How an operator stopped a node they record as stopped (ha_transitions
// fence_method).
const (
	// FenceStop is an instance stopped, which can be started again.
	FenceStop = "stop"
	// FenceTerminate is an instance terminated, which never comes back.
	FenceTerminate = "terminate"
)

// FlowStatus is where a flow is.
type FlowStatus string

const (
	FlowRunning   FlowStatus = "running"
	FlowCompleted FlowStatus = "completed"
	FlowFailed    FlowStatus = "failed"
)

// replicationProtocol is DRBD's synchronous protocol.
const replicationProtocol = "C"

// secretBytes is the shared secret's length before hex encoding. The tool
// accepts at most 64 characters; 48 leave room.
const secretBytes = 24

// finalSyncTimeout is how long a demotion waits for the standby to hold every
// write once the service has stopped.
const finalSyncTimeout = 120 * time.Second

var (
	// ErrFlowInProgress reports a group that already runs a flow.
	ErrFlowInProgress = errors.New("the HA group is already in an HA operation")
	// ErrWrongState reports a group whose state does not allow what was asked.
	ErrWrongState = errors.New("the HA group's state does not allow this")
	// ErrSystemBusy reports a node with jobs that have not ended. A flow does
	// not start beside them: a running backup would hold up a step, and its
	// archive would describe a volume that was being reconfigured under it.
	ErrSystemBusy = errors.New("a node of the HA group has unfinished jobs")
	// ErrNodeSilent reports a node that is not reporting, so that the
	// framework cannot know its host name or that its agent would take a job.
	ErrNodeSilent = errors.New("a node of the HA group is not reporting")
	// ErrAgentOutdated reports a node whose agent cannot take part in an HA
	// operation: its reports lack what confirms a step, or it does not run a
	// job the operation would send it.
	ErrAgentOutdated = errors.New("an agent of the HA group must be upgraded")
	// ErrRolesDisagree reports nodes whose own reports contradict the roles
	// the framework records, which an acknowledgement must not paper over.
	ErrRolesDisagree = errors.New("the nodes' reports do not match their recorded roles")
	// ErrNodeNotStopped reports a node an operator records as stopped that
	// the framework still sees: its agent reports, or its peer sees the link
	// up. The record is contradicted, so nothing is promoted on it.
	ErrNodeNotStopped = errors.New("a node recorded as stopped is still seen")
	// ErrNoSecretKey reports a command that cannot seal or open the peers'
	// shared secret because it was not given the framework's key.
	ErrNoSecretKey = errors.New("the framework's secret key is not loaded")
	// errNoFlow reports a job that belongs to no flow.
	errNoFlow = errors.New("the job belongs to no HA operation")
)

// Flow is an HA operation on a group.
type Flow struct {
	FlowID      string
	GroupID     string
	Kind        FlowKind
	Status      FlowStatus
	Step        int
	Message     string
	RequestedBy string
	StartedAt   time.Time
	UpdatedAt   time.Time
	FinishedAt  *time.Time
	// Stopped is the system the flow relies on being stopped, as its
	// operator recorded it: a failover's primary, or the standby of a resume
	// that could not see it. "" when the flow relies on none.
	Stopped string
	// Jobs are the jobs of every step so far, in step order, with their
	// status as the queue has it.
	Jobs []FlowJob
}

// FlowJob is one job of a flow's step.
type FlowJob struct {
	Step     int
	SystemID string
	JobID    string
	Status   job.Status
	Message  string
}

// Sealer seals and opens the peers' shared secret. *secret.Box is one.
type Sealer interface {
	Seal(plain, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

// secretAAD binds a sealed secret to its group, and keeps it from opening as
// anything else the framework seals.
func secretAAD(groupID string) []byte {
	return []byte("ha-group:" + groupID)
}

// StartContext is what a flow is planned from: the group, locked, with what
// else is going on around it.
type StartContext struct {
	Group GroupStatus
	// Running is the group's flow in progress, if any.
	Running *Flow
	// Active are the unfinished jobs of the group's systems.
	Active []job.Job
	// SealedSecret is the group's shared secret, sealed, if it has one.
	SealedSecret []byte
	// Latest is the group's most recent flow, if any, and LastJob the job of
	// its last step, as the queue has it.
	Latest  *Flow
	LastJob *StepJob
	// Fences are the records behind the group's fences, by fenced system.
	Fences map[string]FenceRecord
}

// StopRecord is an operator's record that a node was stopped outside the
// framework, which only someone outside it can know.
type StopRecord struct {
	// Instance is the cloud instance that was stopped.
	Instance string
	// Method is FenceStop or FenceTerminate.
	Method string
}

// check says what is missing from r, naming the flags that give it.
func (r StopRecord) check(instanceFlag, methodFlag string) error {
	switch {
	case strings.TrimSpace(r.Instance) == "":
		return fmt.Errorf("%w: name the stopped instance with %s", ErrInvalidRequest, instanceFlag)
	case r.Method != FenceStop && r.Method != FenceTerminate:
		return fmt.Errorf("%w: say how the instance was stopped with %s %s or %s",
			ErrInvalidRequest, methodFlag, FenceStop, FenceTerminate)
	}
	return nil
}

// FenceRecord is what stands behind a node's fence: the flow that recorded
// the node stopped, and that flow's record.
type FenceRecord struct {
	FlowID string
	// Kind and StartedAt are the flow's, empty when it is not recorded.
	Kind      FlowKind
	StartedAt *time.Time
	StopRecord
}

// FlowStart is a flow to begin, with the jobs of its first step.
type FlowStart struct {
	FlowID      string
	Kind        FlowKind
	RequestedBy string
	// To is the group's state while the flow runs.
	To State
	// SealedSecret, when set, is stored as the group's shared secret.
	SealedSecret []byte
	Jobs         []PlannedJob
	// Fence, when set, is the system the flow relies on being stopped. It is
	// marked fenced by the flow as the flow starts.
	Fence string
	// Transition, when set, is the switch's audit record.
	Transition *Transition
}

// Transition is what a switch records for audit. Where the switch stands is its
// flow's to say.
type Transition struct {
	// FromPrimary is the primary when the switch was asked for, and ToPrimary
	// the one it leaves serving: the same system for a resume or a rejoin.
	FromPrimary string
	ToPrimary   string
	Approval    model.HAApproval
	// FencedSystemID is the node the operator recorded as stopped, with the
	// instance, how it was stopped and when the record was made. The approver
	// is who confirmed it.
	FencedSystemID   string
	FencedInstance   string
	FenceMethod      string
	FenceConfirmedAt *time.Time
	DataLossAccepted bool
	// LastSyncConfirmedAt is the group's, copied as the switch was asked for.
	LastSyncConfirmedAt *time.Time
}

// TransitionRecord is one switch of a group's history: what was recorded as
// it was asked for, and the flow that carried it out.
type TransitionRecord struct {
	Transition
	Flow Flow
}

// PlannedJob is a job a flow step issues.
type PlannedJob struct {
	JobID    string
	SystemID string
	Kind     job.Kind
	Spec     json.RawMessage
}

// StepJob is a job of the step a flow is on, as the queue has it.
type StepJob struct {
	FlowJob
	Job     job.Job
	Attempt *job.Attempt
}

// AdvanceContext is what a flow's next move is decided from.
type AdvanceContext struct {
	Group GroupStatus
	Flow  Flow
	// Step are the jobs of the step the flow is on.
	Step []StepJob
}

// MoveKind is what a flow does next.
type MoveKind int

const (
	// MoveWait leaves the flow where it is.
	MoveWait MoveKind = iota
	// MoveNext issues the next step's jobs.
	MoveNext
	// MoveComplete ends the flow and moves the group to To.
	MoveComplete
	// MoveFail ends the flow and puts the group in error.
	MoveFail
)

// FlowMove is the outcome of one look at a flow.
type FlowMove struct {
	Kind    MoveKind
	Message string
	// Jobs are the next step's, for MoveNext.
	Jobs []PlannedJob
	// To is the group's state once the flow completes.
	To State
	// SwapRoles switches the two nodes' roles, for MoveNext or MoveComplete, in
	// the transaction that moves the flow on. The jobs of a next step name
	// their systems as the group was before.
	SwapRoles bool
	// Unfence lifts every fence of the group, for MoveNext or MoveComplete.
	Unfence bool
}

// AckContext is what an acknowledgement is decided from.
type AckContext struct {
	Group  GroupStatus
	Latest *Flow
	// LastJob is the job of Latest's last step, as the queue has it.
	LastJob *StepJob
	Active  []job.Job
}

// FlowStore is the persistence the flows need. *PGStore implements it.
type FlowStore interface {
	StartFlow(ctx context.Context, idOrName string, plan func(StartContext) (FlowStart, error), ttl time.Duration) (GroupStatus, Flow, error)
	RunningFlowIDs(ctx context.Context) ([]string, error)
	// RunningFlowID returns the ID of the group's running flow, "" when it
	// has none.
	RunningFlowID(ctx context.Context, groupID string) (string, error)
	AdvanceFlow(ctx context.Context, flowID string, decide func(AdvanceContext) (FlowMove, error), ttl time.Duration) error
	FlowOfJob(ctx context.Context, jobID string) (FlowRef, error)
	SystemInFlow(ctx context.Context, systemID string) (bool, error)
	Acknowledge(ctx context.Context, idOrName string, decide func(AckContext) (State, error), by string) (GroupStatus, error)
	LatestFlow(ctx context.Context, groupID string) (*Flow, error)
	// Transitions returns the group's switches in the order they were asked
	// for.
	Transitions(ctx context.Context, groupID string) ([]TransitionRecord, error)
	// Fences returns the records behind the group's fences, by system.
	Fences(ctx context.Context, groupID string) (map[string]FenceRecord, error)
}

// FlowRef is the flow a job belongs to.
type FlowRef struct {
	FlowID       string
	GroupID      string
	Kind         FlowKind
	Status       FlowStatus
	Step         int
	JobStep      int
	SealedSecret []byte
}

// FlowService runs HA flows. It is also what the job queue asks about HA
// jobs (job.Flows).
type FlowService struct {
	store FlowStore
	// box is nil for commands that neither set up nor claim: they never seal
	// or open the secret.
	box     Sealer
	timings Timings
	jobTTL  time.Duration
	newID   func() string
	// secret makes a new shared secret.
	secret func() (string, error)
}

// NewFlowService returns a FlowService over store. box may be nil for a
// command that only reads; jobTTL is how long an HA job waits for its agent.
func NewFlowService(store FlowStore, box Sealer, t Timings, jobTTL time.Duration, newID func() string) *FlowService {
	return &FlowService{store: store, box: box, timings: t, jobTTL: jobTTL, newID: newID, secret: newSecret}
}

// newSecret draws a shared secret.
func newSecret() (string, error) {
	b := make([]byte, secretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("draw a shared secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// Compile-time check that FlowService answers the job queue's questions.
var _ job.Flows = (*FlowService)(nil)

// SetupOptions are what a setup request can ask beyond the group's spec.
type SetupOptions struct {
	// OverwriteDisk lets each node use a data disk that has no signature but
	// holds data, writing over it. Without it such a disk is refused.
	OverwriteDisk bool
}

// Setup starts replication setup on a registered group: the standby's side
// first. The group is configuring until both sides are up, then syncing.
func (f *FlowService) Setup(ctx context.Context, idOrName, requestedBy string, opts SetupOptions) (GroupStatus, Flow, error) {
	flowID := f.newID()
	return f.store.StartFlow(ctx, idOrName, func(c StartContext) (FlowStart, error) {
		gs := c.Group
		if err := f.startable(c, FlowSetup, StateRegistered); err != nil {
			return FlowStart{}, err
		}
		if err := f.bothReporting(gs); err != nil {
			return FlowStart{}, err
		}
		// A fence outlives a teardown that failed before lifting it. Set up
		// again, the fenced node would be a standby that can never be
		// promoted.
		for _, n := range []Node{gs.Primary, gs.Standby} {
			if n.Fenced {
				return FlowStart{}, fmt.Errorf("%w: the %s (%s) is fenced; run ha teardown first",
					ErrWrongState, n.Role, n.SystemID)
			}
		}
		if gs.Primary.Disk == "" || gs.Standby.Disk == "" {
			return FlowStart{}, fmt.Errorf("%w: the group was registered without data disks, for a resource "+
				"configured by hand; register one with --primary-disk and --standby-disk to have it set up", ErrInvalidRequest)
		}
		sealed, err := f.sealedSecret(gs.GroupID, c.SealedSecret)
		if err != nil {
			return FlowStart{}, err
		}
		spec, err := setupSpec(gs, flowID, 1, gs.Standby, gs.Primary, false, 0, opts.OverwriteDisk)
		if err != nil {
			return FlowStart{}, err
		}
		start := FlowStart{
			FlowID: flowID, Kind: FlowSetup, RequestedBy: requestedBy, To: StateConfiguring,
			Jobs: []PlannedJob{{JobID: f.newID(), SystemID: gs.Standby.SystemID, Kind: job.KindReplicationSetup, Spec: spec}},
		}
		if c.SealedSecret == nil {
			start.SealedSecret = sealed
		}
		return start, nil
	}, f.jobTTL)
}

// Teardown starts removing replication from a group: the primary's side
// first, so that the service stops before its standby goes. The group is
// configuring until both sides are down, then registered.
func (f *FlowService) Teardown(ctx context.Context, idOrName, requestedBy string) (GroupStatus, Flow, error) {
	flowID := f.newID()
	return f.store.StartFlow(ctx, idOrName, func(c StartContext) (FlowStart, error) {
		gs := c.Group
		if err := f.startable(c, FlowTeardown, StateRegistered, StateSyncing, StateProtected, StateDegraded); err != nil {
			return FlowStart{}, err
		}
		if err := f.bothReporting(gs); err != nil {
			return FlowStart{}, err
		}
		spec, err := teardownSpec(gs, flowID, 1)
		if err != nil {
			return FlowStart{}, err
		}
		return FlowStart{
			FlowID: flowID, Kind: FlowTeardown, RequestedBy: requestedBy, To: StateConfiguring,
			Jobs: []PlannedJob{{JobID: f.newID(), SystemID: gs.Primary.SystemID, Kind: job.KindReplicationTeardown, Spec: spec}},
		}, nil
	}, f.jobTTL)
}

// Switchover starts a planned switch on a protected group: the primary stops
// the service and steps down, then the standby is promoted and starts it. The
// group is switching until the new primary serves, then degraded until the
// evaluator sees the pair in sync under the new roles.
//
// Both nodes must be seen in sync now, and their agents must run the jobs
// they would be sent: found out only after the demotion, an agent that cannot
// promote would leave the service stopped.
func (f *FlowService) Switchover(ctx context.Context, idOrName, requestedBy string, approval model.HAApproval) (GroupStatus, Flow, error) {
	if err := approved(approval); err != nil {
		return GroupStatus{}, Flow{}, err
	}
	flowID := f.newID()
	return f.store.StartFlow(ctx, idOrName, func(c StartContext) (FlowStart, error) {
		gs := c.Group
		if err := f.startable(c, FlowSwitchover, StateProtected); err != nil {
			return FlowStart{}, err
		}
		if err := f.bothReporting(gs); err != nil {
			return FlowStart{}, err
		}
		for _, n := range []Node{gs.Primary, gs.Standby} {
			if n.Fenced {
				return FlowStart{}, fmt.Errorf("%w: the %s (%s) is fenced", ErrWrongState, n.Role, n.SystemID)
			}
			want := "Secondary"
			if n.Role == RolePrimary {
				want = "Primary"
			}
			if why := inSync(n.Report.Replication, want); why != "" {
				return FlowStart{}, fmt.Errorf("%w: the %s (%s) %s; a switch starts only from a pair in sync",
					ErrWrongState, n.Role, n.SystemID, why)
			}
		}
		for _, need := range []struct {
			n    Node
			kind job.Kind
		}{{gs.Primary, job.KindHADemote}, {gs.Standby, job.KindHAPromote}} {
			if err := runsKind(need.n, need.kind); err != nil {
				return FlowStart{}, err
			}
		}
		spec, err := json.Marshal(model.HADemoteSpec{
			FlowID: flowID, Step: 1, Resource: gs.Resource.Name, MountPoint: gs.Resource.MountPoint,
			ServiceUnit: gs.Service.Unit, FinalSyncTimeoutSec: int(finalSyncTimeout / time.Second),
		})
		if err != nil {
			return FlowStart{}, fmt.Errorf("encode the demotion job: %w", err)
		}
		return FlowStart{
			FlowID: flowID, Kind: FlowSwitchover, RequestedBy: requestedBy, To: StateSwitching,
			Jobs: []PlannedJob{{JobID: f.newID(), SystemID: gs.Primary.SystemID, Kind: job.KindHADemote, Spec: spec}},
			Transition: &Transition{
				FromPrimary: gs.Primary.SystemID, ToPrimary: gs.Standby.SystemID, Approval: approval,
				LastSyncConfirmedAt: gs.LastSyncConfirmedAt,
			},
		}, nil
	}, f.jobTTL)
}

// FailoverOptions are what a failover needs beyond its approval.
type FailoverOptions struct {
	// Fenced is the operator's record that the primary was stopped. Whoever
	// approved the failover confirmed it.
	Fenced StopRecord
	// AcceptDataLoss accepts that writes after the last sync observed may be
	// lost. Nothing can show the standby holds them, so it is always needed.
	AcceptDataLoss bool
}

// Failover starts promoting the standby of a group whose primary an operator
// recorded as stopped. The primary is fenced as it starts; once the standby
// serves the roles switch, and the group is degraded until the fenced node
// rejoins.
//
// A failover that failed is asked again on its own terms: see failoverAgain.
func (f *FlowService) Failover(ctx context.Context, idOrName, requestedBy string, approval model.HAApproval, opts FailoverOptions) (GroupStatus, Flow, error) {
	if err := approved(approval); err != nil {
		return GroupStatus{}, Flow{}, err
	}
	if err := opts.Fenced.check("--fenced-instance", "--fence-method"); err != nil {
		return GroupStatus{}, Flow{}, err
	}
	if !opts.AcceptDataLoss {
		return GroupStatus{}, Flow{}, fmt.Errorf("%w: nothing shows the standby holds the primary's last writes; "+
			"accept their loss with --accept-data-loss", ErrInvalidRequest)
	}
	flowID := f.newID()
	return f.store.StartFlow(ctx, idOrName, func(c StartContext) (FlowStart, error) {
		gs := c.Group
		p, s := gs.Primary, gs.Standby
		again, fence := failoverAgain(c)
		if again == nil {
			if err := f.startable(c, FlowFailover, StateFailoverPending); err != nil {
				return FlowStart{}, err
			}
			if p.LastContactAt != nil && gs.Now.Sub(*p.LastContactAt) <= f.timings.StaleAfter {
				return FlowStart{}, f.stillSeen(gs, p)
			}
		} else {
			if err := f.startable(c, FlowFailover, StateError, StateDegraded, StateFailoverPending); err != nil {
				return FlowStart{}, err
			}
			if err := f.askedAgain(c, *again, fence, opts.Fenced); err != nil {
				return FlowStart{}, err
			}
		}
		if err := f.promotable(gs, s, again != nil); err != nil {
			return FlowStart{}, err
		}
		spec, err := promoteSpec(gs, flowID, 1, model.HAPeerFenced)
		if err != nil {
			return FlowStart{}, err
		}
		confirmed := gs.Now
		start := FlowStart{
			FlowID: flowID, Kind: FlowFailover, RequestedBy: requestedBy, To: StateSwitching,
			Jobs: []PlannedJob{{JobID: f.newID(), SystemID: s.SystemID, Kind: job.KindHAPromote, Spec: spec}},
			Transition: &Transition{
				FromPrimary: p.SystemID, ToPrimary: s.SystemID, Approval: approval,
				FencedSystemID: p.SystemID, FencedInstance: opts.Fenced.Instance, FenceMethod: opts.Fenced.Method,
				FenceConfirmedAt: &confirmed, DataLossAccepted: true, LastSyncConfirmedAt: gs.LastSyncConfirmedAt,
			},
		}
		// Asked again, the primary stays fenced by the failover that first
		// recorded it stopped.
		if again == nil {
			start.Fence = p.SystemID
		}
		return start, nil
	}, f.jobTTL)
}

// failoverAgain returns the failed failover a request asks again, with the
// fence it relied on, or nil for a first request: the group's last flow is a
// failover that failed promoting this standby, on this primary recorded as
// stopped, and the primary is still fenced by a failover.
//
// That failover is the one that first recorded it stopped: a first request
// fences the primary itself, and only a request asked again leaves the fence
// as it found it.
//
// The group's state does not decide it. A standby left Primary by the failed
// failover blocks an acknowledgement, and one acknowledged while silent would
// meet a first request's conditions no longer.
func failoverAgain(c StartContext) (*Flow, FenceRecord) {
	l, p := c.Latest, c.Group.Primary
	if l == nil || l.Kind != FlowFailover || l.Status != FlowFailed || l.Stopped != p.SystemID ||
		len(l.Jobs) == 0 || l.Jobs[0].SystemID != c.Group.Standby.SystemID || !p.Fenced {
		return nil, FenceRecord{}
	}
	fence, ok := c.Fences[p.SystemID]
	if !ok || fence.Kind != FlowFailover {
		return nil, FenceRecord{}
	}
	return l, fence
}

// askedAgain checks what a failover asked again needs beyond a promotable
// standby: the same instance as the fence it relies on, a primary that has
// not reported since that fence, and a standby measured after the failed
// failover's last job ended, whatever that job's outcome.
func (f *FlowService) askedAgain(c StartContext, failed Flow, fence FenceRecord, rec StopRecord) error {
	gs := c.Group
	p, s := gs.Primary, gs.Standby
	if rec.Instance != fence.Instance {
		return fmt.Errorf("%w: failover %s recorded the primary (%s) stopped as instance %s, not %s; "+
			"asked again, the failover names the same instance", ErrInvalidRequest, fence.FlowID, p.SystemID,
			orUnknown(fence.Instance), rec.Instance)
	}
	// However long ago: a node that reported after it was recorded stopped
	// was not stopped then.
	if p.LastContactAt != nil && fence.StartedAt != nil && p.LastContactAt.After(*fence.StartedAt) {
		return fmt.Errorf("%w: the primary (%s) contacted the framework at %s, after failover %s recorded it "+
			"as stopped", ErrNodeNotStopped, p.SystemID, p.LastContactAt.Format(time.RFC3339), fence.FlowID)
	}
	sj := c.LastJob
	if sj == nil || sj.Job.FinishedAt == nil {
		return fmt.Errorf("failover %s has no ended job to measure the standby after", failed.FlowID)
	}
	if !evidence(s, *sj.Job.FinishedAt, gs.Now, f.timings.StaleAfter) {
		return fmt.Errorf("%w: waiting for a report from the standby (%s) measured after job %s ended",
			ErrNodeSilent, s.SystemID, sj.JobID)
	}
	return nil
}

// stillSeen is the refusal of a record that n was stopped while it still
// contacts the framework. The contact just before a stop stays recent for a
// while after it, so this does not say the record is false: waiting is.
func (f *FlowService) stillSeen(gs GroupStatus, n Node) error {
	return fmt.Errorf("%w: the %s (%s) contacted the framework %s ago; stop it and wait until that is older than %s",
		ErrNodeNotStopped, n.Role, n.SystemID, gs.Now.Sub(*n.LastContactAt).Round(time.Second), f.timings.StaleAfter)
}

// promotable checks that the standby can be promoted beside a primary
// recorded as stopped: not fenced, reporting as a current agent able to
// promote, its disk up to date, and seeing neither a Primary peer nor the
// link up. A link that is up means the primary is up.
//
// It must be Secondary, unless primaryToo: a failover asked again may find
// the standby promoted by the attempt that failed.
func (f *FlowService) promotable(gs GroupStatus, s Node, primaryToo bool) error {
	if s.Fenced {
		return fmt.Errorf("%w: the standby (%s) is fenced, and a fenced node does not hold what was written "+
			"since; run ha rejoin first", ErrWrongState, s.SystemID)
	}
	if err := f.reporting(gs, s); err != nil {
		return err
	}
	if err := runsKind(s, job.KindHAPromote); err != nil {
		return err
	}
	r := s.Report.Replication
	switch {
	case r == nil || r.Error != "" || r.ResourceAbsent:
		return fmt.Errorf("%w: the standby (%s) reports no replication state", ErrWrongState, s.SystemID)
	case r.Role != drbdSecondary && (!primaryToo || r.Role != drbdPrimary):
		return fmt.Errorf("%w: the standby (%s) reports itself %s, not Secondary", ErrWrongState, s.SystemID,
			orUnknown(r.Role))
	case r.Disk != drbdUpToDate:
		return fmt.Errorf("%w: the standby (%s) reports its disk %s, not UpToDate", ErrWrongState, s.SystemID,
			orUnknown(r.Disk))
	case r.PeerRole == drbdPrimary:
		return fmt.Errorf("%w: the standby (%s) reports its peer Primary", ErrWrongState, s.SystemID)
	case r.Connection == drbdConnected:
		return fmt.Errorf("%w: the standby (%s) reports the link to the primary connected, so the primary is up",
			ErrNodeNotStopped, s.SystemID)
	}
	return nil
}

// ResumeOptions are what a resume needs beyond its approval.
type ResumeOptions struct {
	// StandbyStopped is the operator's record that the standby was stopped,
	// which a resume needs unless the primary sees the standby connected and
	// Secondary. Whoever approved the resume confirmed it.
	StandbyStopped *StopRecord
}

// Resume starts promoting the primary again without switching roles, as after
// it rebooted or its service stopped. The group is switching until the primary
// serves, then degraded for the evaluator.
//
// The standby is either seen by the primary itself, connected and Secondary,
// or recorded as stopped and fenced as the resume starts. Its own report of
// being Secondary is not enough: it may have been promoted by hand since.
func (f *FlowService) Resume(ctx context.Context, idOrName, requestedBy string, approval model.HAApproval, opts ResumeOptions) (GroupStatus, Flow, error) {
	if err := approved(approval); err != nil {
		return GroupStatus{}, Flow{}, err
	}
	if rec := opts.StandbyStopped; rec != nil {
		if err := rec.check("--standby-stopped-instance", "--stop-method"); err != nil {
			return GroupStatus{}, Flow{}, err
		}
	}
	flowID := f.newID()
	return f.store.StartFlow(ctx, idOrName, func(c StartContext) (FlowStart, error) {
		gs := c.Group
		p, s := gs.Primary, gs.Standby
		if err := f.startable(c, FlowResume, StateFailoverPending, StateDegraded); err != nil {
			return FlowStart{}, err
		}
		if p.Fenced {
			return FlowStart{}, fmt.Errorf("%w: the primary (%s) is fenced", ErrWrongState, p.SystemID)
		}
		if err := f.reporting(gs, p); err != nil {
			return FlowStart{}, err
		}
		if err := runsKind(p, job.KindHAPromote); err != nil {
			return FlowStart{}, err
		}
		r := p.Report.Replication
		switch {
		case r == nil || r.Error != "" || r.ResourceAbsent:
			return FlowStart{}, fmt.Errorf("%w: the primary (%s) reports no replication state", ErrWrongState, p.SystemID)
		case r.Disk != drbdUpToDate:
			return FlowStart{}, fmt.Errorf("%w: the primary (%s) reports its disk %s, not UpToDate", ErrWrongState,
				p.SystemID, orUnknown(r.Disk))
		case r.PeerRole == drbdPrimary:
			return FlowStart{}, fmt.Errorf("%w: the primary (%s) reports its peer Primary", ErrWrongState, p.SystemID)
		}

		t := &Transition{FromPrimary: p.SystemID, ToPrimary: p.SystemID, Approval: approval,
			LastSyncConfirmedAt: gs.LastSyncConfirmedAt}
		start := FlowStart{FlowID: flowID, Kind: FlowResume, RequestedBy: requestedBy, To: StateSwitching, Transition: t}
		peer := model.HAPeerConnected
		if rec := opts.StandbyStopped; rec == nil {
			if r.Connection != drbdConnected || r.PeerRole != drbdSecondary {
				return FlowStart{}, fmt.Errorf("%w: the primary (%s) does not see the standby connected and Secondary "+
					"(the link is %s, the peer %s); if the standby is stopped, record it with "+
					"--standby-stopped-instance and --stop-method", ErrWrongState, p.SystemID,
					orUnknown(r.Connection), orUnknown(r.PeerRole))
			}
		} else {
			if s.LastContactAt != nil && gs.Now.Sub(*s.LastContactAt) <= f.timings.StaleAfter {
				return FlowStart{}, f.stillSeen(gs, s)
			}
			if r.Connection == drbdConnected {
				return FlowStart{}, fmt.Errorf("%w: the primary (%s) reports the link to the standby connected",
					ErrNodeNotStopped, p.SystemID)
			}
			peer = model.HAPeerStopped
			confirmed := gs.Now
			t.FencedSystemID, t.FencedInstance, t.FenceMethod, t.FenceConfirmedAt =
				s.SystemID, rec.Instance, rec.Method, &confirmed
			// A standby fenced already, as by a failover, keeps the record
			// that fenced it; this one is the resume's own.
			if !s.Fenced {
				start.Fence = s.SystemID
			}
		}
		spec, err := promoteSpec(gs, flowID, 1, peer)
		if err != nil {
			return FlowStart{}, err
		}
		start.Jobs = []PlannedJob{{JobID: f.newID(), SystemID: p.SystemID, Kind: job.KindHAPromote, Spec: spec}}
		return start, nil
	}, f.jobTTL)
}

// Rejoin starts bringing a degraded group's fenced standby back, by an ordinary
// connection: first the primary waits for it, then it connects. Its fence is
// lifted once both nodes report the pair in sync, and the group is degraded for
// the evaluator.
//
// Nothing is discarded. A fenced node that wrote on its own since is refused
// by DRBD and the rejoin fails, for an operator to resolve the split-brain by
// hand and ask again. The primary has to stay Primary throughout: that is
// what keeps the fenced node from ever overwriting it.
func (f *FlowService) Rejoin(ctx context.Context, idOrName, requestedBy string, approval model.HAApproval) (GroupStatus, Flow, error) {
	if err := approved(approval); err != nil {
		return GroupStatus{}, Flow{}, err
	}
	flowID := f.newID()
	return f.store.StartFlow(ctx, idOrName, func(c StartContext) (FlowStart, error) {
		gs := c.Group
		p, s := gs.Primary, gs.Standby
		if err := f.startable(c, FlowRejoin, StateDegraded); err != nil {
			return FlowStart{}, err
		}
		switch {
		case p.Fenced:
			return FlowStart{}, fmt.Errorf("%w: the primary (%s) is fenced", ErrWrongState, p.SystemID)
		case !s.Fenced:
			return FlowStart{}, fmt.Errorf("%w: the standby (%s) is not fenced, and only a fenced standby rejoins",
				ErrWrongState, s.SystemID)
		}
		if err := f.bothReporting(gs); err != nil {
			return FlowStart{}, err
		}
		for _, n := range []Node{p, s} {
			if err := runsKind(n, job.KindHARejoin); err != nil {
				return FlowStart{}, err
			}
		}
		pr, sr := p.Report.Replication, s.Report.Replication
		switch {
		case !upAndRead(sr):
			return FlowStart{}, fmt.Errorf("%w: the standby (%s) reports no replication state; start its "+
				"resource without the service", ErrWrongState, s.SystemID)
		case sr.Role == drbdPrimary:
			return FlowStart{}, fmt.Errorf("%w: the standby (%s) reports itself Primary: someone promoted it, and "+
				"what it wrote is not discarded by a rejoin; resolve it by hand", ErrWrongState, s.SystemID)
		case !upAndRead(pr) || pr.Role != drbdPrimary:
			return FlowStart{}, fmt.Errorf("%w: the primary (%s) does not report itself Primary", ErrWrongState, p.SystemID)
		case !unitActive(p.Report.Service):
			return FlowStart{}, fmt.Errorf("%w: the primary (%s) does not report %s active", ErrWrongState,
				p.SystemID, gs.Service.Unit)
		}
		spec, err := rejoinSpec(gs, flowID, 1, model.HARejoinSurvivor)
		if err != nil {
			return FlowStart{}, err
		}
		return FlowStart{
			FlowID: flowID, Kind: FlowRejoin, RequestedBy: requestedBy, To: StateSwitching,
			Jobs: []PlannedJob{{JobID: f.newID(), SystemID: p.SystemID, Kind: job.KindHARejoin, Spec: spec}},
			Transition: &Transition{FromPrimary: p.SystemID, ToPrimary: p.SystemID, Approval: approval,
				LastSyncConfirmedAt: gs.LastSyncConfirmedAt},
		}, nil
	}, f.jobTTL)
}

// rejoinSpec is the job of side for step of flowID.
func rejoinSpec(gs GroupStatus, flowID string, step int, side string) (json.RawMessage, error) {
	b, err := json.Marshal(model.HARejoinSpec{
		FlowID: flowID, Step: step, Resource: gs.Resource.Name, MountPoint: gs.Resource.MountPoint,
		ServiceUnit: gs.Service.Unit, Side: side,
	})
	if err != nil {
		return nil, fmt.Errorf("encode the rejoin job: %w", err)
	}
	return b, nil
}

// upAndRead reports a replication state that was read and is up.
func upAndRead(r *model.HAReplicationStatus) bool {
	return r != nil && r.Error == "" && !r.ResourceAbsent
}

// promoteSpec is the job that promotes the group's node for step of flowID,
// beside a peer as peer says.
func promoteSpec(gs GroupStatus, flowID string, step int, peer string) (json.RawMessage, error) {
	b, err := json.Marshal(model.HAPromoteSpec{
		FlowID: flowID, Step: step, Resource: gs.Resource.Name, Device: gs.Resource.Device,
		MountPoint: gs.Resource.MountPoint, ServiceUnit: gs.Service.Unit, Peer: peer,
	})
	if err != nil {
		return nil, fmt.Errorf("encode the promotion job: %w", err)
	}
	return b, nil
}

// inSync says why r does not show the node as role in a pair in sync, or ""
// when it does. An amount out of sync that was not measured is not zero.
func inSync(r *model.HAReplicationStatus, role string) string {
	switch {
	case r == nil || r.Error != "" || r.ResourceAbsent:
		return "reports no replication state"
	case r.Role != role:
		return fmt.Sprintf("reports itself %s, not %s", orUnknown(r.Role), role)
	case r.Connection != "Connected" || r.Sync != "Established":
		return fmt.Sprintf("reports the link %s (%s)", orUnknown(r.Connection), orUnknown(r.Sync))
	case r.Disk != "UpToDate" || r.PeerDisk != "UpToDate":
		return fmt.Sprintf("reports the disks %s/%s", orUnknown(r.Disk), orUnknown(r.PeerDisk))
	case r.OutOfSyncBytes == nil:
		return "does not report how much is out of sync"
	case *r.OutOfSyncBytes != 0:
		return fmt.Sprintf("reports %d bytes out of sync", *r.OutOfSyncBytes)
	}
	return ""
}

// runsKind checks that n's agent runs the jobs of kind, by its latest report.
func runsKind(n Node, kind job.Kind) error {
	if n.Report == nil || !slices.Contains(n.Report.JobKinds, string(kind)) {
		return fmt.Errorf("%w: the %s (%s) does not run %s jobs; upgrade the agent on %s, "+
			"then ask again after its next report", ErrAgentOutdated, n.Role, n.SystemID, kind, n.SystemID)
	}
	return nil
}

// approved checks that a switch says who approved it.
func approved(a model.HAApproval) error {
	if strings.TrimSpace(a.ApprovedBy) == "" {
		return fmt.Errorf("%w: a switch needs to say who approved it", ErrInvalidRequest)
	}
	return nil
}

// startable checks what every flow needs before it starts: no flow running,
// a state it starts from, and no job left on either node.
func (f *FlowService) startable(c StartContext, kind FlowKind, from ...State) error {
	gs := c.Group
	switch {
	case c.Running != nil:
		return fmt.Errorf("%w: %s %s is still running", ErrFlowInProgress, c.Running.Kind, c.Running.FlowID)
	case !slices.Contains(from, gs.State):
		return fmt.Errorf("%w: the group is %s, and %s starts from %s",
			ErrWrongState, gs.State, kind, joinStates(from))
	case len(c.Active) > 0:
		ids := make([]string, 0, len(c.Active))
		for _, j := range c.Active {
			ids = append(ids, fmt.Sprintf("%s (%s, %s)", j.JobID, j.Kind, j.Status))
		}
		return fmt.Errorf("%w: wait for %s", ErrSystemBusy, strings.Join(ids, ", "))
	}
	return nil
}

// bothReporting checks that both nodes report, as a current agent does, for
// a flow that sends jobs to both or confirms its steps on both. A failover
// and a resume judge each node by what they need of it instead.
func (f *FlowService) bothReporting(gs GroupStatus) error {
	// A node that is not reporting would leave its job queued until it
	// expired; asking now is the quicker way to learn that. A node's host
	// name also comes from its report, and the resource file needs it.
	for _, n := range []Node{gs.Primary, gs.Standby} {
		if !fresh(n, gs.Now, f.timings.StaleAfter) || n.Report.Hostname == "" {
			return f.silent(n)
		}
		if err := reportsCurrent(n); err != nil {
			return err
		}
	}
	return nil
}

// reporting checks that n has reported in time, as a current agent does.
func (f *FlowService) reporting(gs GroupStatus, n Node) error {
	if !fresh(n, gs.Now, f.timings.StaleAfter) {
		return f.silent(n)
	}
	return reportsCurrent(n)
}

func (f *FlowService) silent(n Node) error {
	return fmt.Errorf("%w: the %s (%s) has not reported in the last %s", ErrNodeSilent, n.Role, n.SystemID,
		f.timings.StaleAfter)
}

// reportsCurrent checks that n's reports can confirm a step: an older agent's
// carry neither the observation token nor an explicit resource absence, and
// an operation waiting on them would never end.
func reportsCurrent(n Node) error {
	if v := n.Report.HAReportVersion; v < model.CurrentHAReportVersion {
		return fmt.Errorf("%w: the %s (%s) sends reports of format %d, and HA operations need format %d; "+
			"upgrade its agent, then ask again after its next report", ErrAgentOutdated, n.Role, n.SystemID,
			max(v, 1), model.CurrentHAReportVersion)
	}
	return nil
}

// sealedSecret returns the group's shared secret, sealed: the one it has,
// once it is known to open under this key, or a new one.
func (f *FlowService) sealedSecret(groupID string, sealed []byte) ([]byte, error) {
	if f.box == nil {
		return nil, ErrNoSecretKey
	}
	if sealed != nil {
		// Checked now rather than at claim time, when the only sign of a key
		// that changed would be every job of the flow failing.
		if _, err := f.box.Open(sealed, secretAAD(groupID)); err != nil {
			return nil, fmt.Errorf("open the group's shared secret: %w", err)
		}
		return sealed, nil
	}
	plain, err := f.secret()
	if err != nil {
		return nil, err
	}
	out, err := f.box.Seal([]byte(plain), secretAAD(groupID))
	if err != nil {
		return nil, fmt.Errorf("seal the group's shared secret: %w", err)
	}
	return out, nil
}

// Acknowledge clears a group's error once the nodes allow it: no HA job left
// to run, no node claiming a role the framework does not record for it, and
// no step whose outcome is unknown on a node that has not reported since.
//
// A group whose last flow was a setup or a teardown that failed goes back to
// registered, from where either can be asked for again: both redo only what
// is not already so. Any other error, such as two primaries or a switch that
// failed, goes to degraded, and the evaluator judges the group from there: a
// failed switch leaves replication up, which a setup must not be asked for
// over.
func (f *FlowService) Acknowledge(ctx context.Context, idOrName, by string) (GroupStatus, error) {
	return f.store.Acknowledge(ctx, idOrName, func(c AckContext) (State, error) {
		gs := c.Group
		if gs.State != StateError {
			return "", fmt.Errorf("%w: the group is %s, and only an error is acknowledged", ErrWrongState, gs.State)
		}
		var waiting []string
		for _, j := range c.Active {
			if j.Kind.HA() {
				waiting = append(waiting, fmt.Sprintf("%s (%s, %s)", j.JobID, j.Kind, j.Status))
			}
		}
		if len(waiting) > 0 {
			return "", fmt.Errorf("%w: wait for %s", ErrSystemBusy, strings.Join(waiting, ", "))
		}
		if s := gs.Standby; fresh(s, gs.Now, f.timings.StaleAfter) && s.Report.Replication != nil &&
			s.Report.Replication.Error == "" && s.Report.Replication.Role == "Primary" {
			return "", fmt.Errorf("%w: the standby (%s) reports itself Primary; "+
				"demote it by hand, or switch roles, before acknowledging", ErrRolesDisagree, s.SystemID)
		}
		// The agent stopped reporting partway through the step, so what the
		// node did is unknown. Acknowledged on older reports, the next
		// operation could start from a node nobody has seen since.
		if sj := c.LastJob; sj != nil && outcomeUnknown(*sj) {
			n, ok := nodeOf(gs, sj.SystemID)
			if !ok || sj.Job.FinishedAt == nil || !evidence(n, *sj.Job.FinishedAt, gs.Now, f.timings.StaleAfter) {
				return "", fmt.Errorf("%w: waiting for a report from %s measured after job %s ended",
					ErrNodeSilent, sj.SystemID, sj.JobID)
			}
		}
		if l := c.Latest; l != nil && l.Status == FlowFailed && (l.Kind == FlowSetup || l.Kind == FlowTeardown) {
			return StateRegistered, nil
		}
		return StateDegraded, nil
	}, by)
}

// outcomeUnknown reports a step job that ended without its agent saying how:
// its lease ran out, and the sweeper failed it. The attempt is closed as
// unknown just after the job fails, so one not yet closed is unknown too.
func outcomeUnknown(sj StepJob) bool {
	return sj.Job.Status == job.StatusFailed && sj.Attempt != nil &&
		(sj.Attempt.Outcome == job.OutcomeUnknown || sj.Attempt.FinishedAt == nil)
}

// LatestFlow returns the group's most recent flow, nil if it has had none.
func (f *FlowService) LatestFlow(ctx context.Context, groupID string) (*Flow, error) {
	return f.store.LatestFlow(ctx, groupID)
}

// Transitions returns the group's switchovers, failovers, resumes and rejoins,
// oldest first, each with the flow that carried it out. Setups and teardowns
// are not switches and have no record.
func (f *FlowService) Transitions(ctx context.Context, groupID string) ([]TransitionRecord, error) {
	return f.store.Transitions(ctx, groupID)
}

// Fences returns what stands behind each fence of the group, by system: the
// flow that recorded the node stopped, and the instance and method recorded.
// A node fenced without such a flow is not in it.
func (f *FlowService) Fences(ctx context.Context, groupID string) (map[string]FenceRecord, error) {
	return f.store.Fences(ctx, groupID)
}

// AdvanceAll moves every running flow on as far as its jobs and its nodes'
// reports allow. A flow that fails to advance is reported through the error
// and does not hold up the others.
func (f *FlowService) AdvanceAll(ctx context.Context) (int, error) {
	ids, err := f.store.RunningFlowIDs(ctx)
	if err != nil {
		return 0, err
	}
	var errs []error
	advanced := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return advanced, ctx.Err()
		}
		if err := f.store.AdvanceFlow(ctx, id, f.decide, f.jobTTL); err != nil {
			errs = append(errs, fmt.Errorf("advance HA operation %s: %w", id, err))
			continue
		}
		advanced++
	}
	return advanced, errors.Join(errs...)
}

// AdvanceGroup moves the group's running flow on, if it has one, as far as its
// jobs and its nodes' reports allow. It is what a recorded report calls, so
// that a step the report bears out moves on at once. A flow that ends before
// the group's lock is held is left alone, as in AdvanceAll.
func (f *FlowService) AdvanceGroup(ctx context.Context, groupID string) error {
	flowID, err := f.store.RunningFlowID(ctx, groupID)
	if err != nil {
		return err
	}
	if flowID == "" {
		return nil
	}
	return f.store.AdvanceFlow(ctx, flowID, f.decide, f.jobTTL)
}

// decide is one look at a running flow.
func (f *FlowService) decide(c AdvanceContext) (FlowMove, error) {
	return DecideFlow(c, f.timings.StaleAfter, f.newID)
}

// DecideFlow is the next move of a running flow. It is a pure function of its
// arguments apart from newID, so that the rules can be tested as a table.
//
// A step's job has to complete and then the node has to bear it out in a
// report measured after the job ended. A node that does not within
// staleAfter stops the flow: the job said one thing and the node, as far as
// anyone can tell, another.
//
// A kind it does not know is an error, not a teardown: a flow started by a
// later release must not be judged by rules that were not written for it.
func DecideFlow(c AdvanceContext, staleAfter time.Duration, newID func() string) (FlowMove, error) {
	switch c.Flow.Kind {
	case FlowSetup, FlowTeardown, FlowSwitchover, FlowFailover, FlowResume, FlowRejoin:
	default:
		return FlowMove{}, fmt.Errorf("%s is a %q operation, which this release does not run", c.Flow.FlowID, c.Flow.Kind)
	}
	if len(c.Step) != 1 {
		return FlowMove{}, fmt.Errorf("step %d of %s has %d jobs; each step has one", c.Flow.Step, c.Flow.FlowID, len(c.Step))
	}
	sj := c.Step[0]
	node, ok := nodeOf(c.Group, sj.SystemID)
	if !ok {
		return FlowMove{}, fmt.Errorf("system %s of step %d is not a node of the group", sj.SystemID, sj.Step)
	}
	what := fmt.Sprintf("%s step %d on the %s", c.Flow.Kind, sj.Step, node.Role)

	switch sj.Job.Status {
	case job.StatusCompleted:
	case job.StatusFailed, job.StatusCancelled:
		msg := sj.Job.Message
		if msg == "" {
			msg = "no reason given"
		}
		return FlowMove{Kind: MoveFail, Message: fmt.Sprintf("The %s failed: %s", what, msg)}, nil
	default:
		return FlowMove{Kind: MoveWait}, nil
	}

	if sj.Job.FinishedAt == nil {
		return FlowMove{}, fmt.Errorf("job %s completed without a finish time", sj.Job.JobID)
	}
	finished := *sj.Job.FinishedAt
	if c.Flow.Kind == FlowSwitchover && sj.Step == 1 {
		// The job's own measurement is what shows the standby held every
		// write when the primary stepped down; the reports since cannot.
		if why := finalSyncShown(sj); why != "" {
			return FlowMove{Kind: MoveFail, Message: fmt.Sprintf(
				"The %s reported success, but %s; the roles are unchanged", what, why)}, nil
		}
	}
	var (
		expect string
		borne  bool
		err    error
	)
	if c.Flow.Kind == FlowRejoin && sj.Step == 2 {
		var wrong string
		if expect, borne, wrong = rejoined(c.Group, finished, c.Group.Now, staleAfter); wrong != "" {
			return FlowMove{Kind: MoveFail, Message: fmt.Sprintf(
				"The fenced standby connected, but %s; it stays fenced", wrong)}, nil
		}
	} else if expect, borne, err = bearsOut(c.Flow.Kind, sj.Step, node, c.Group.Service, finished, c.Group.Now, staleAfter); err != nil {
		return FlowMove{}, err
	}
	if !borne {
		if c.Group.Now.Sub(finished) <= staleAfter {
			return FlowMove{Kind: MoveWait}, nil
		}
		return FlowMove{Kind: MoveFail, Message: fmt.Sprintf(
			"The %s reported success, but the node's reports in the %s since do not show %s",
			what, staleAfter, expect)}, nil
	}

	switch {
	case c.Flow.Kind == FlowSetup && sj.Step == 1:
		spec, err := primarySetupSpec(sj)
		if err != nil {
			return FlowMove{}, err
		}
		return FlowMove{Kind: MoveNext, Message: "Standby set up; setting up the primary", Jobs: []PlannedJob{{
			JobID: newID(), SystemID: c.Group.Primary.SystemID, Kind: job.KindReplicationSetup, Spec: spec,
		}}}, nil
	case c.Flow.Kind == FlowSetup:
		return FlowMove{Kind: MoveComplete, To: StateSyncing,
			Message: "Both sides set up; the standby is catching up"}, nil
	case c.Flow.Kind == FlowTeardown && sj.Step == 1:
		spec, err := teardownSpec(c.Group, c.Flow.FlowID, 2)
		if err != nil {
			return FlowMove{}, err
		}
		return FlowMove{Kind: MoveNext, Message: "Primary taken down; taking the standby down", Jobs: []PlannedJob{{
			JobID: newID(), SystemID: c.Group.Standby.SystemID, Kind: job.KindReplicationTeardown, Spec: spec,
		}}}, nil
	case c.Flow.Kind == FlowTeardown:
		// Both nodes are shown with the resource down and the service
		// stopped: no fence still has a reason to hold.
		return FlowMove{Kind: MoveComplete, To: StateRegistered, Unfence: true,
			Message: "Replication removed; the data and its metadata are still on the disks"}, nil
	case c.Flow.Kind == FlowSwitchover && sj.Step == 1:
		// From here the standby is the one to serve, so the roles switch
		// now, with its promotion issued in the same transaction. The job
		// names it as the group was before the switch.
		next := c.Group.Standby
		if next.Fenced {
			return FlowMove{Kind: MoveFail, Message: fmt.Sprintf(
				"The primary stepped down, but the standby (%s) is fenced and cannot be promoted; "+
					"the roles are unchanged and the service is stopped", next.SystemID)}, nil
		}
		spec, err := promoteSpec(c.Group, c.Flow.FlowID, 2, model.HAPeerConnected)
		if err != nil {
			return FlowMove{}, err
		}
		return FlowMove{Kind: MoveNext, SwapRoles: true,
			Message: fmt.Sprintf("%s stepped down with %s holding every write; promoting %s",
				c.Group.Primary.SystemID, next.SystemID, next.SystemID),
			Jobs: []PlannedJob{{JobID: newID(), SystemID: next.SystemID, Kind: job.KindHAPromote, Spec: spec}}}, nil
	case c.Flow.Kind == FlowSwitchover:
		return FlowMove{Kind: MoveComplete, To: StateDegraded, Message: nowServes(c.Group, node)}, nil
	case c.Flow.Kind == FlowFailover:
		// The standby serves: the roles switch as the flow completes, and
		// the old primary, still fenced, becomes the standby.
		return FlowMove{Kind: MoveComplete, To: StateDegraded, SwapRoles: true, Message: nowServes(c.Group, node)}, nil
	case c.Flow.Kind == FlowResume:
		return FlowMove{Kind: MoveComplete, To: StateDegraded,
			Message: fmt.Sprintf("%s (%s) serves again", node.SystemID, node.Address)}, nil
	case c.Flow.Kind == FlowRejoin && sj.Step == 1:
		// The primary waits for its peer; now the fenced node connects.
		victim := c.Group.Standby
		spec, err := rejoinSpec(c.Group, c.Flow.FlowID, 2, model.HARejoinVictim)
		if err != nil {
			return FlowMove{}, err
		}
		return FlowMove{Kind: MoveNext, Message: fmt.Sprintf("%s waits for its peer; connecting %s", node.SystemID, victim.SystemID),
			Jobs: []PlannedJob{{JobID: newID(), SystemID: victim.SystemID, Kind: job.KindHARejoin, Spec: spec}}}, nil
	default: // FlowRejoin step 2
		// Both nodes show the pair in sync: the fence no longer holds.
		return FlowMove{Kind: MoveComplete, To: StateDegraded, Unfence: true,
			Message: fmt.Sprintf("%s rejoined as the standby, in sync with %s", c.Group.Standby.SystemID, c.Group.Primary.SystemID)}, nil
	}
}

// rejoined reports whether both nodes show a fenced standby rejoined, each in a
// report measured after the rejoin's last job ended, and describes that for a
// message. The primary's view alone would not do: it is connected whichever way
// a resynchronization runs.
//
// wrong says why the rejoin must stop, when a report shows the
// resynchronization running towards the primary.
func rejoined(gs GroupStatus, finished, now time.Time, staleAfter time.Duration) (expect string, borne bool, wrong string) {
	expect = "the primary Primary and the standby Secondary with the service stopped, connected and in sync"
	p, s := gs.Primary, gs.Standby
	pSeen, sSeen := evidence(p, finished, now, staleAfter), evidence(s, finished, now, staleAfter)
	if pSeen && upAndRead(p.Report.Replication) && syncTowards[p.Report.Replication.Sync] {
		return expect, false, fmt.Sprintf("the primary (%s) reports itself %s: the resynchronization runs towards it",
			p.SystemID, p.Report.Replication.Sync)
	}
	if sSeen && upAndRead(s.Report.Replication) && syncFrom[s.Report.Replication.Sync] {
		return expect, false, fmt.Sprintf("the standby (%s) reports itself %s: the resynchronization runs from it",
			s.SystemID, s.Report.Replication.Sync)
	}
	if !pSeen || !sSeen {
		return expect, false, ""
	}
	return expect, inSync(p.Report.Replication, drbdPrimary) == "" && inSync(s.Report.Replication, drbdSecondary) == "" &&
		serviceStopped(s.Report.Service), ""
}

// The replication states of a node a resynchronization runs towards, and of
// one it runs from (DRBD 9).
var (
	syncTowards = setOf("StartingSyncT", "WFBitMapT", "WFSyncUUID", "SyncTarget", "PausedSyncT")
	syncFrom    = setOf("StartingSyncS", "WFBitMapS", "SyncSource", "PausedSyncS")
)

// nowServes is the message of a switch that leaves n serving: clients are
// not repointed, so it says where to.
func nowServes(gs GroupStatus, n Node) string {
	to := gs.ServiceAddress
	if to == "" {
		to = "clients"
	}
	return fmt.Sprintf("%s (%s) now serves; repoint %s to it", n.SystemID, n.Address, to)
}

// finalSyncShown says why a demotion's result does not show the standby
// holding every write when the primary stepped down, or "" when it does.
func finalSyncShown(sj StepJob) string {
	if sj.Attempt == nil || len(sj.Attempt.Result) == 0 {
		return "it sent no result"
	}
	var res model.ReplicationJobResult
	if err := json.Unmarshal(sj.Attempt.Result, &res); err != nil {
		return "its result could not be read"
	}
	fs := res.FinalSync
	switch {
	case fs == nil:
		return "its result has no final synchronization"
	case fs.Connection != "Connected" || fs.Replication != "Established" || fs.Disk != "UpToDate" || fs.PeerDisk != "UpToDate":
		return fmt.Sprintf("its final synchronization shows the link %s (%s) and the disks %s/%s",
			orUnknown(fs.Connection), orUnknown(fs.Replication), orUnknown(fs.Disk), orUnknown(fs.PeerDisk))
	case fs.OutOfSyncBytes == nil:
		return "its final synchronization did not measure what was out of sync"
	case *fs.OutOfSyncBytes != 0:
		return fmt.Sprintf("its final synchronization left %d bytes out of sync", *fs.OutOfSyncBytes)
	}
	return ""
}

// bearsOut reports whether the node's report shows what the step was to
// achieve, and describes that for a message.
//
// Only a report measured after the job ended counts (evidence). One measured
// before and delivered after would show the node as the job found it.
func bearsOut(kind FlowKind, step int, n Node, svc ServiceSpec, finished, now time.Time, staleAfter time.Duration) (string, bool, error) {
	var expect string
	switch {
	case kind == FlowSetup && step == 1:
		expect = "the resource up as Secondary"
	case kind == FlowSetup && step == 2:
		expect = "the resource up as Primary"
	case kind == FlowTeardown && (step == 1 || step == 2):
		expect = "the resource absent and the service stopped"
	case kind == FlowSwitchover && step == 1:
		expect = "the resource Secondary and the service stopped"
	case kind == FlowRejoin && step == 1:
		expect = "the resource Primary, the service active and the link waiting for the peer or up"
	case kind == FlowSwitchover && step == 2, kind == FlowFailover && step == 1, kind == FlowResume && step == 1:
		expect = "the resource Primary and the service active with its port open"
		if svc.HealthPath != "" {
			expect += " and its health API answering"
		}
	default:
		return "", false, fmt.Errorf("a %s operation has no step %d", kind, step)
	}
	if !evidence(n, finished, now, staleAfter) {
		return expect, false, nil
	}
	r := n.Report.Replication
	readable := upAndRead(r)
	switch {
	case kind == FlowSetup:
		want := "Secondary"
		if step == 2 {
			want = "Primary"
		}
		return expect, readable && r.Role == want, nil
	case kind == FlowTeardown:
		// Absent, not merely unreadable: a status that failed to read says
		// nothing about whether the resource came down.
		return expect, r != nil && r.Error == "" && r.ResourceAbsent && serviceStopped(n.Report.Service), nil
	case kind == FlowSwitchover && step == 1:
		return expect, readable && r.Role == "Secondary" && serviceStopped(n.Report.Service), nil
	case kind == FlowRejoin:
		return expect, readable && r.Role == "Primary" && unitActive(n.Report.Service) &&
			(r.Connection == "Connecting" || r.Connection == drbdConnected), nil
	default: // a promotion, checked above: what the evaluator asks of a primary
		rep := n.Report
		serving := unitActive(rep.Service) && rep.Port != nil && rep.Port.Open &&
			(svc.HealthPath == "" || httpOK(rep.HealthAPI))
		return expect, readable && r.Role == "Primary" && serving, nil
	}
}

// evidence reports whether n's latest report can confirm a step whose job
// ended at finished:
//
//   - it was measured after the job ended: the observation token it carries
//     was handed out after that, and measurements begin only once the answer
//     carrying the token has arrived;
//   - the token is not later than the report's own arrival, which a token
//     the framework handed out cannot be;
//   - the report is still fresh: a framework that was stopped for a while can
//     find an old report that meets the first two.
//
// Both times are the store's clock, never a node's.
func evidence(n Node, finished, now time.Time, staleAfter time.Duration) bool {
	if n.Report == nil || n.ReceivedAt == nil || n.Report.ObservedAfter == nil {
		return false
	}
	token := *n.Report.ObservedAfter
	return token.After(finished) && !token.After(*n.ReceivedAt) && now.Sub(*n.ReceivedAt) <= staleAfter
}

// serviceStopped reports a unit read as stopped. A unit whose state could not
// be read is not.
func serviceStopped(u *model.HAUnitCheck) bool {
	return u != nil && u.Error == "" && (u.ActiveState == "inactive" || u.ActiveState == "failed")
}

// nodeOf returns the node of gs that systemID is.
func nodeOf(gs GroupStatus, systemID string) (Node, bool) {
	switch systemID {
	case gs.Primary.SystemID:
		return gs.Primary, true
	case gs.Standby.SystemID:
		return gs.Standby, true
	}
	return Node{}, false
}

// replicationNode describes n for a resource file.
func replicationNode(n Node) model.ReplicationNode {
	host := ""
	if n.Report != nil {
		host = n.Report.Hostname
	}
	return model.ReplicationNode{Hostname: host, Address: n.Address, NodeID: n.NodeID, Disk: n.Disk}
}

// setupSpec is the job that sets self's side up.
func setupSpec(gs GroupStatus, flowID string, step int, self, peer Node, initialPrimary bool, peerDiskBytes int64, overwriteDisk bool) (json.RawMessage, error) {
	spec := model.ReplicationSetupSpec{
		FlowID:         flowID,
		Step:           step,
		Resource:       gs.Resource.Name,
		Device:         gs.Resource.Device,
		MountPoint:     gs.Resource.MountPoint,
		Port:           gs.Resource.Port,
		Protocol:       replicationProtocol,
		ServiceUnit:    gs.Service.Unit,
		Self:           replicationNode(self),
		Peer:           replicationNode(peer),
		InitialPrimary: initialPrimary,
		PeerDiskBytes:  peerDiskBytes,
		OverwriteDisk:  overwriteDisk,
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("encode the setup job: %w", err)
	}
	return b, nil
}

// primarySetupSpec is the primary's setup job, made from the standby's. The
// two describe the same resource, so the primary's is the standby's turned
// around: built from the group again, a host name reported in between would
// give the two nodes different resource files.
func primarySetupSpec(standby StepJob) (json.RawMessage, error) {
	var spec model.ReplicationSetupSpec
	if err := json.Unmarshal(standby.Job.Spec, &spec); err != nil {
		return nil, fmt.Errorf("read the standby's setup job %s: %w", standby.Job.JobID, err)
	}
	var result model.ReplicationJobResult
	if standby.Attempt != nil && len(standby.Attempt.Result) > 0 {
		if err := json.Unmarshal(standby.Attempt.Result, &result); err != nil {
			return nil, fmt.Errorf("read the result of the standby's setup job %s: %w", standby.Job.JobID, err)
		}
	}
	spec.Step = 2
	spec.Self, spec.Peer = spec.Peer, spec.Self
	spec.InitialPrimary = true
	spec.PeerDiskBytes = result.DiskBytes
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("encode the setup job: %w", err)
	}
	return b, nil
}

// teardownSpec is the job that takes a node's side down.
func teardownSpec(gs GroupStatus, flowID string, step int) (json.RawMessage, error) {
	b, err := json.Marshal(model.ReplicationTeardownSpec{
		FlowID:      flowID,
		Step:        step,
		Resource:    gs.Resource.Name,
		MountPoint:  gs.Resource.MountPoint,
		ServiceUnit: gs.Service.Unit,
	})
	if err != nil {
		return nil, fmt.Errorf("encode the teardown job: %w", err)
	}
	return b, nil
}

// joinStates lists states for a message.
func joinStates(states []State) string {
	out := make([]string, len(states))
	for i, s := range states {
		out[i] = string(s)
	}
	return strings.Join(out, ", ")
}

// InProgress implements job.Flows.
func (f *FlowService) InProgress(ctx context.Context, systemID string) (bool, error) {
	return f.store.SystemInFlow(ctx, systemID)
}

// Admit implements job.Flows. A setup job is given the peers' shared secret,
// which is opened here and nowhere else; it is never written into a job.
func (f *FlowService) Admit(ctx context.Context, j job.Job) (*model.ReplicationAccess, error) {
	ref, err := f.current(ctx, j)
	if err != nil {
		return nil, err
	}
	if j.Kind != job.KindReplicationSetup {
		return nil, nil
	}
	if f.box == nil {
		return nil, ErrNoSecretKey
	}
	if ref.SealedSecret == nil {
		return nil, fmt.Errorf("group %s has no shared secret for setup job %s", ref.GroupID, j.JobID)
	}
	plain, err := f.box.Open(ref.SealedSecret, secretAAD(ref.GroupID))
	if err != nil {
		return nil, fmt.Errorf("open the shared secret of group %s: %w", ref.GroupID, err)
	}
	return &model.ReplicationAccess{SharedSecret: string(plain)}, nil
}

// Current implements job.Flows.
func (f *FlowService) Current(ctx context.Context, j job.Job) error {
	_, err := f.current(ctx, j)
	return err
}

// current returns the flow j belongs to when j is still that flow's step, and
// job.ErrFlowMoved when it is not.
func (f *FlowService) current(ctx context.Context, j job.Job) (FlowRef, error) {
	ref, err := f.store.FlowOfJob(ctx, j.JobID)
	switch {
	case errors.Is(err, errNoFlow):
		return FlowRef{}, fmt.Errorf("%w: %w", job.ErrFlowMoved, err)
	case err != nil:
		return FlowRef{}, err
	case ref.Status != FlowRunning:
		return FlowRef{}, fmt.Errorf("%w: %s %s is %s", job.ErrFlowMoved, ref.Kind, ref.FlowID, ref.Status)
	case ref.Step != ref.JobStep:
		return FlowRef{}, fmt.Errorf("%w: %s %s is on step %d, and this job is step %d",
			job.ErrFlowMoved, ref.Kind, ref.FlowID, ref.Step, ref.JobStep)
	}
	return ref, nil
}
