//go:build !rescue

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cloud-barista/ai-ha/pkg/agent/ha/replication"
	"github.com/cloud-barista/ai-ha/pkg/agent/worker"
	apimodel "github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

// fakeConfigurer records what the runners hand it.
type fakeConfigurer struct {
	secret     string
	demoted    apimodel.HADemoteSpec
	promoted   apimodel.HAPromoteSpec
	rejoined   apimodel.HARejoinSpec
	checkpoint func(context.Context) error
	result     replication.Result
	err        error
}

func (f *fakeConfigurer) Setup(_ context.Context, _ apimodel.ReplicationSetupSpec, secret string) (replication.Result, error) {
	f.secret = secret
	return f.result, f.err
}

func (f *fakeConfigurer) Teardown(context.Context, apimodel.ReplicationTeardownSpec) (replication.Result, error) {
	return f.result, f.err
}

func (f *fakeConfigurer) Demote(_ context.Context, spec apimodel.HADemoteSpec) (replication.Result, error) {
	f.demoted = spec
	return f.result, f.err
}

func (f *fakeConfigurer) Promote(_ context.Context, spec apimodel.HAPromoteSpec, checkpoint func(context.Context) error) (replication.Result, error) {
	f.promoted, f.checkpoint = spec, checkpoint
	return f.result, f.err
}

func (f *fakeConfigurer) Rejoin(_ context.Context, spec apimodel.HARejoinSpec) (replication.Result, error) {
	f.rejoined = spec
	return f.result, f.err
}

func setupJob(t *testing.T, access *apimodel.ReplicationAccess) worker.Job {
	t.Helper()
	spec, err := json.Marshal(apimodel.ReplicationSetupSpec{Resource: "aiha-1", InitialPrimary: true})
	if err != nil {
		t.Fatal(err)
	}
	return worker.Job{ID: "j", Kind: apimodel.JobKindReplicationSetup, Spec: spec, Replication: access}
}

// The secret travels in the claim only. A claim without one is a fault, and
// the job stops before anything on the node is touched.
func TestReplicationSetupNeedsTheClaimsSecret(t *testing.T) {
	f := &fakeConfigurer{}
	_, err := replicationSetupRunner{c: f}.Run(context.Background(), setupJob(t, nil), nil)
	if err == nil || !strings.Contains(err.Error(), "no shared secret") {
		t.Fatalf("err = %v", err)
	}
	if f.secret != "" {
		t.Error("setup ran without a secret")
	}
}

// A failed setup still reports the steps it took, so that an operator sees
// where it stopped; the outcome message never carries the secret.
func TestReplicationSetupReportsItsStepsEitherWay(t *testing.T) {
	steps := replication.Result{Steps: []apimodel.ReplicationStep{
		{Name: replication.StepCreateMetadata, Done: true}, {Name: replication.StepFormat, Done: false},
	}, Role: "Primary", Disk: "UpToDate"}

	f := &fakeConfigurer{result: steps, err: errors.New("start ai.service: exit status 1")}
	out, err := replicationSetupRunner{c: f}.Run(context.Background(),
		setupJob(t, &apimodel.ReplicationAccess{SharedSecret: "s3cr3t-s3cr3t-s3cr3t"}), nil)
	if err == nil || out.Detail == nil {
		t.Fatalf("failed setup: outcome %+v, err %v", out, err)
	}
	if f.secret != "s3cr3t-s3cr3t-s3cr3t" {
		t.Errorf("secret = %q", f.secret)
	}

	f = &fakeConfigurer{result: steps}
	out, err = replicationSetupRunner{c: f}.Run(context.Background(),
		setupJob(t, &apimodel.ReplicationAccess{SharedSecret: "s3cr3t-s3cr3t-s3cr3t"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "Set up as primary of aiha-1 (Primary, disk UpToDate); did create-metadata; already so: format-volume"
	if out.Message != want {
		t.Errorf("message = %q, want %q", out.Message, want)
	}
	if strings.Contains(out.Message, "s3cr3t") {
		t.Error("the message carries the secret")
	}
}

// A switching job's spec reaches the configurer, and a promotion is handed
// the worker's checkpoint. A failed one still reports its measurement.
func TestSwitchingRunners(t *testing.T) {
	spec, err := json.Marshal(apimodel.HADemoteSpec{Resource: "aiha-1", FinalSyncTimeoutSec: 120})
	if err != nil {
		t.Fatal(err)
	}
	oos := int64(4096)
	f := &fakeConfigurer{
		result: replication.Result{FinalSync: &apimodel.HAFinalSync{Connection: "Connected", OutOfSyncBytes: &oos}},
		err:    errors.New("the peer did not catch up"),
	}
	out, err := haDemoteRunner{c: f}.Run(context.Background(), worker.Job{Kind: apimodel.JobKindHADemote, Spec: spec}, nil)
	if err == nil || f.demoted.Resource != "aiha-1" || f.demoted.FinalSyncTimeoutSec != 120 {
		t.Fatalf("demote: err %v, spec %+v", err, f.demoted)
	}
	if res, ok := out.Detail.(replication.Result); !ok || res.FinalSync == nil || *res.FinalSync.OutOfSyncBytes != oos {
		t.Errorf("failed demotion detail = %+v", out.Detail)
	}

	spec, err = json.Marshal(apimodel.HAPromoteSpec{Resource: "aiha-1", ServiceUnit: "ai.service", Peer: apimodel.HAPeerConnected})
	if err != nil {
		t.Fatal(err)
	}
	called := false
	f = &fakeConfigurer{result: replication.Result{Role: "Primary", Disk: "UpToDate",
		Steps: []apimodel.ReplicationStep{{Name: replication.StepPromote, Done: true}}}}
	out, err = haPromoteRunner{c: f}.Run(context.Background(), worker.Job{
		Kind: apimodel.JobKindHAPromote, Spec: spec,
		Checkpoint: func(context.Context) error { called = true; return nil },
	}, nil)
	if err != nil || f.promoted.Peer != apimodel.HAPeerConnected || f.checkpoint == nil {
		t.Fatalf("promote: err %v, spec %+v", err, f.promoted)
	}
	if err := f.checkpoint(context.Background()); err != nil || !called {
		t.Error("the configurer was not handed the worker's checkpoint")
	}
	if want := "Serving ai.service from this node (Primary, disk UpToDate); did promote"; out.Message != want {
		t.Errorf("message = %q, want %q", out.Message, want)
	}
}

// A rejoin says which side it ran and where the link ended, and a failed one
// still reports the link: StandAlone sends an operator to the kernel log.
func TestRejoinRunner(t *testing.T) {
	for _, tc := range []struct {
		side, link string
		steps      []apimodel.ReplicationStep
		want       string
	}{
		{apimodel.HARejoinSurvivor, "Connecting",
			[]apimodel.ReplicationStep{{Name: replication.StepConnect, Done: true}},
			"Waiting for the fenced peer on aiha-1 (Primary, disk UpToDate, link Connecting); did connect"},
		{apimodel.HARejoinSurvivor, "Connected",
			[]apimodel.ReplicationStep{{Name: replication.StepConnect}},
			"Connected to the fenced peer on aiha-1 (Primary, disk UpToDate, link Connected); nothing needed doing"},
		{apimodel.HARejoinVictim, "Connected",
			[]apimodel.ReplicationStep{{Name: replication.StepDisconnect}, {Name: replication.StepConnect, Done: true}},
			"Connected to the primary on aiha-1 (Primary, disk UpToDate, link Connected); did connect; already so: disconnect"},
	} {
		spec, err := json.Marshal(apimodel.HARejoinSpec{Resource: "aiha-1", Side: tc.side})
		if err != nil {
			t.Fatal(err)
		}
		f := &fakeConfigurer{result: replication.Result{Role: "Primary", Disk: "UpToDate", Connection: tc.link, Steps: tc.steps}}
		out, err := haRejoinRunner{c: f}.Run(context.Background(), worker.Job{Kind: apimodel.JobKindHARejoin, Spec: spec}, nil)
		if err != nil || f.rejoined.Side != tc.side || f.rejoined.Resource != "aiha-1" {
			t.Fatalf("err %v, spec %+v", err, f.rejoined)
		}
		if out.Message != tc.want {
			t.Errorf("message = %q, want %q", out.Message, tc.want)
		}
	}

	spec, err := json.Marshal(apimodel.HARejoinSpec{Resource: "aiha-1", Side: apimodel.HARejoinVictim})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeConfigurer{result: replication.Result{Role: "Secondary", Connection: "StandAlone"},
		err: errors.New("ip-10-0-1-10 did not connect (StandAlone)")}
	out, err := haRejoinRunner{c: f}.Run(context.Background(), worker.Job{Kind: apimodel.JobKindHARejoin, Spec: spec}, nil)
	if err == nil {
		t.Fatal("a failed rejoin succeeded")
	}
	if res, ok := out.Detail.(replication.Result); !ok || res.Connection != "StandAlone" {
		t.Errorf("failed rejoin detail = %+v", out.Detail)
	}
}
