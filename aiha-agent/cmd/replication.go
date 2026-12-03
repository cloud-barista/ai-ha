//go:build !rescue

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/agent/ha/replication"
	"github.com/cloud-barista/ai-ha/pkg/agent/worker"
	apimodel "github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/cloud-barista/ai-ha/pkg/backup/sysinfo"
)

// replicationCommandTimeout bounds one command of a replication job. Making
// the metadata or the filesystem of a large volume takes longer than the
// inventory's commands, which are bounded at 30 seconds.
const replicationCommandTimeout = 5 * time.Minute

// replicationConfigurer is what the replication runners drive.
type replicationConfigurer interface {
	Setup(ctx context.Context, spec apimodel.ReplicationSetupSpec, secret string) (replication.Result, error)
	Teardown(ctx context.Context, spec apimodel.ReplicationTeardownSpec) (replication.Result, error)
	Demote(ctx context.Context, spec apimodel.HADemoteSpec) (replication.Result, error)
	Promote(ctx context.Context, spec apimodel.HAPromoteSpec, checkpoint func(context.Context) error) (replication.Result, error)
	Rejoin(ctx context.Context, spec apimodel.HARejoinSpec) (replication.Result, error)
}

// newReplicationConfigurer returns the Configurer the agent's jobs use.
func newReplicationConfigurer() *replication.Configurer {
	return replication.New(sysinfo.ExecRunner{Timeout: replicationCommandTimeout})
}

// replicationSetupRunner carries out replication-setup jobs.
type replicationSetupRunner struct{ c replicationConfigurer }

// Run implements worker.Runner. The steps taken are reported whether the
// job succeeds or not, so that an operator sees where a failed setup stopped.
func (r replicationSetupRunner) Run(ctx context.Context, j worker.Job, _ *atomic.Int64) (worker.Outcome, error) {
	var spec apimodel.ReplicationSetupSpec
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		return worker.Outcome{}, fmt.Errorf("decode the replication setup job: %w", err)
	}
	if j.Replication == nil {
		return worker.Outcome{}, errors.New("the claim carried no shared secret for the replication resource")
	}
	res, err := r.c.Setup(ctx, spec, j.Replication.SharedSecret)
	if err != nil {
		return worker.Outcome{Detail: res}, err
	}
	role := "standby"
	if spec.InitialPrimary {
		role = "primary"
	}
	return worker.Outcome{
		Message: fmt.Sprintf("Set up as %s of %s (%s, disk %s); %s", role, spec.Resource, res.Role, res.Disk, describeSteps(res)),
		Detail:  res,
	}, nil
}

// replicationTeardownRunner carries out replication-teardown jobs.
type replicationTeardownRunner struct{ c replicationConfigurer }

// Run implements worker.Runner.
func (r replicationTeardownRunner) Run(ctx context.Context, j worker.Job, _ *atomic.Int64) (worker.Outcome, error) {
	var spec apimodel.ReplicationTeardownSpec
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		return worker.Outcome{}, fmt.Errorf("decode the replication teardown job: %w", err)
	}
	res, err := r.c.Teardown(ctx, spec)
	if err != nil {
		return worker.Outcome{Detail: res}, err
	}
	return worker.Outcome{
		Message: fmt.Sprintf("Took %s down; the data and its metadata are still on the disk; %s", spec.Resource, describeSteps(res)),
		Detail:  res,
	}, nil
}

// haDemoteRunner carries out ha-demote jobs: the first step of a planned
// switch, on the primary. It follows the periodic reports' cancels: its one
// change that matters, becoming Secondary, is safe to take.
type haDemoteRunner struct{ c replicationConfigurer }

// Run implements worker.Runner. The last replication state measured is
// reported whether the job succeeds or not: the framework switches roles only
// on one that shows the peer held every write.
func (r haDemoteRunner) Run(ctx context.Context, j worker.Job, _ *atomic.Int64) (worker.Outcome, error) {
	var spec apimodel.HADemoteSpec
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		return worker.Outcome{}, fmt.Errorf("decode the demotion job: %w", err)
	}
	res, err := r.c.Demote(ctx, spec)
	if err != nil {
		return worker.Outcome{Detail: res}, err
	}
	return worker.Outcome{
		Message: fmt.Sprintf("Stepped down from %s (%s, disk %s) with the peer holding every write; %s",
			spec.Resource, res.Role, res.Disk, describeSteps(res)),
		Detail: res,
	}, nil
}

// haPromoteRunner carries out ha-promote jobs. It checks with the framework
// right before each step that changes the node (worker.Job.Checkpoint).
type haPromoteRunner struct{ c replicationConfigurer }

// Run implements worker.Runner.
func (r haPromoteRunner) Run(ctx context.Context, j worker.Job, _ *atomic.Int64) (worker.Outcome, error) {
	var spec apimodel.HAPromoteSpec
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		return worker.Outcome{}, fmt.Errorf("decode the promotion job: %w", err)
	}
	res, err := r.c.Promote(ctx, spec, j.Checkpoint)
	if err != nil {
		return worker.Outcome{Detail: res}, err
	}
	return worker.Outcome{
		Message: fmt.Sprintf("Serving %s from this node (%s, disk %s); %s", spec.ServiceUnit, res.Role, res.Disk, describeSteps(res)),
		Detail:  res,
	}, nil
}

// haRejoinRunner carries out ha-rejoin jobs. It follows the periodic reports'
// cancels: it never discards anything, so its steps are safe to take.
type haRejoinRunner struct{ c replicationConfigurer }

// Run implements worker.Runner. The link the job ended on is reported whether
// it succeeds or not: an operator who sees it StandAlone looks for a
// split-brain.
func (r haRejoinRunner) Run(ctx context.Context, j worker.Job, _ *atomic.Int64) (worker.Outcome, error) {
	var spec apimodel.HARejoinSpec
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		return worker.Outcome{}, fmt.Errorf("decode the rejoin job: %w", err)
	}
	res, err := r.c.Rejoin(ctx, spec)
	if err != nil {
		return worker.Outcome{Detail: res}, err
	}
	what := "Connected to the fenced peer"
	if spec.Side == apimodel.HARejoinVictim {
		what = "Connected to the primary"
	}
	if res.Connection != "Connected" {
		what = "Waiting for the fenced peer"
	}
	return worker.Outcome{
		Message: fmt.Sprintf("%s on %s (%s, disk %s, link %s); %s", what, spec.Resource, res.Role, res.Disk,
			res.Connection, describeSteps(res)),
		Detail: res,
	}, nil
}

// describeSteps says which steps a job did and which it found already done.
func describeSteps(res replication.Result) string {
	var done, already []string
	for _, s := range res.Steps {
		if s.Done {
			done = append(done, s.Name)
		} else {
			already = append(already, s.Name)
		}
	}
	switch {
	case len(done) == 0:
		return "nothing needed doing"
	case len(already) == 0:
		return "did " + strings.Join(done, ", ")
	default:
		return "did " + strings.Join(done, ", ") + "; already so: " + strings.Join(already, ", ")
	}
}
