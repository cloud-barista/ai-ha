package replication

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

// servingNode is the primary of a healthy group: Primary, linked to an up to
// date Secondary, the volume mounted and the service running.
func servingNode(t *testing.T) *node {
	n := newNode(t)
	n.loadModule()
	n.up, n.role, n.disk = true, "Primary", "UpToDate"
	n.connection, n.peerRole, n.peerDisk = "Connected", "Secondary", "UpToDate"
	n.volumeSig = "ext4"
	n.units[mountUnit] = &unitProps{load: "loaded", active: "active", file: "static"}
	n.units[testService] = &unitProps{load: "loaded", active: "active", file: "disabled"}
	return n
}

// standbyNode is the standby of a healthy group, or the old primary once it
// stepped down.
func standbyNode(t *testing.T) *node {
	n := servingNode(t)
	n.role = "Secondary"
	n.units[mountUnit].active = "inactive"
	n.units[testService].active = "inactive"
	return n
}

// withClock makes the configurer's waits run on a clock that moves only when
// it sleeps.
func withClock(c *Configurer) {
	now := time.Unix(1_800_000_000, 0)
	c.now = func() time.Time { return now }
	c.sleep = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}
}

func demoteSpec() model.HADemoteSpec {
	return model.HADemoteSpec{
		FlowID: "4d5e6f7a8b9c0d1e", Step: 1, Resource: testResource,
		MountPoint: "/data", ServiceUnit: testService, FinalSyncTimeoutSec: 120,
	}
}

func promoteSpec(peer string) model.HAPromoteSpec {
	return model.HAPromoteSpec{
		FlowID: "4d5e6f7a8b9c0d1e", Step: 2, Resource: testResource, Device: "/dev/drbd0",
		MountPoint: "/data", ServiceUnit: testService, Peer: peer,
	}
}

// callIndex returns where the first command starting with prefix was run, -1
// when it was not.
func (n *node) callIndex(prefix string) int {
	for i, c := range n.calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestDemoteOfThePrimary(t *testing.T) {
	n := servingNode(t)
	res, err := n.configurer("ip-10-0-1-10").Demote(context.Background(), demoteSpec())
	if err != nil {
		t.Fatal(err)
	}
	stopSvc, unmount, secondary := n.callIndex("systemctl stop -- "+testService),
		n.callIndex("systemctl stop -- "+mountUnit), n.callIndex("drbdadm secondary "+testResource)
	if stopSvc < 0 || unmount < stopSvc || secondary < unmount {
		t.Fatalf("not stopped, unmounted, then stepped down: %v", n.calls)
	}
	for _, s := range []string{StepStopService, StepUnmount, StepConfirmFinalSync, StepDemote} {
		if !stepDone(t, res, s) {
			t.Errorf("%s not done: %+v", s, res.Steps)
		}
	}
	if res.Role != "Secondary" || res.Disk != "UpToDate" {
		t.Errorf("ended as %s/%s", res.Role, res.Disk)
	}
	fs := res.FinalSync
	if fs == nil || fs.Connection != "Connected" || fs.Replication != "Established" || fs.Disk != "UpToDate" ||
		fs.PeerDisk != "UpToDate" || fs.OutOfSyncBytes == nil || *fs.OutOfSyncBytes != 0 {
		t.Errorf("final sync %+v", fs)
	}
	if n.role != "Secondary" || n.units[testService].active != "inactive" || n.units[mountUnit].active != "inactive" {
		t.Errorf("node left %s, service %s, mount %s", n.role, n.units[testService].active, n.units[mountUnit].active)
	}
}

func TestRepeatedDemoteStillMeasuresTheFinalSync(t *testing.T) {
	n := standbyNode(t)
	res, err := n.configurer("ip-10-0-1-10").Demote(context.Background(), demoteSpec())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{StepStopService, StepUnmount, StepDemote} {
		if stepDone(t, res, s) {
			t.Errorf("%s redone", s)
		}
	}
	if !stepDone(t, res, StepConfirmFinalSync) || res.FinalSync == nil {
		t.Errorf("final sync not measured: %+v", res)
	}
	if n.ran("systemctl stop") || n.ran("drbdadm secondary") {
		t.Errorf("changed a node already stepped down: %v", n.calls)
	}
}

func TestDemoteWaitsForThePeerToCatchUp(t *testing.T) {
	n := servingNode(t)
	n.outOfSyncKiB, n.syncAfter = 8, 3
	c := n.configurer("ip-10-0-1-10")
	withClock(c)
	res, err := c.Demote(context.Background(), demoteSpec())
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalSync == nil || res.FinalSync.OutOfSyncBytes == nil || *res.FinalSync.OutOfSyncBytes != 0 {
		t.Errorf("final sync %+v", res.FinalSync)
	}
	if n.role != "Secondary" {
		t.Errorf("node left %s", n.role)
	}
}

func TestDemoteGivesUpWithTheServiceStopped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*node)
		oos     *int64
	}{
		{"blocks still out of sync", func(n *node) { n.outOfSyncKiB = 8 }, new(int64(8 << 10))},
		// A status without the amount says nothing about it: it is not zero.
		{"amount not measured", func(n *node) { n.unmeasured = true }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := servingNode(t)
			tc.prepare(n)
			c := n.configurer("ip-10-0-1-10")
			withClock(c)
			res, err := c.Demote(context.Background(), demoteSpec())
			if err == nil || errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want a failure after changing the node", err)
			}
			if !strings.Contains(err.Error(), "left stopped") {
				t.Errorf("err = %v", err)
			}
			if n.ran("drbdadm secondary") || n.role != "Primary" {
				t.Errorf("stepped down without the final sync: %v", n.calls)
			}
			if n.units[testService].active != "inactive" || n.ran("systemctl start") {
				t.Errorf("service %s after giving up: %v", n.units[testService].active, n.calls)
			}
			fs := res.FinalSync
			if fs == nil {
				t.Fatal("no final sync measurement in the result")
			}
			if (fs.OutOfSyncBytes == nil) != (tc.oos == nil) || (tc.oos != nil && *fs.OutOfSyncBytes != *tc.oos) {
				t.Errorf("out of sync %v, want %v", fs.OutOfSyncBytes, tc.oos)
			}
			if !stepDone(t, res, StepStopService) || !stepDone(t, res, StepUnmount) {
				t.Errorf("steps %+v", res.Steps)
			}
		})
	}
}

func TestDemoteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*node, *model.HADemoteSpec)
		want    string
	}{
		{"resource down", func(n *node, _ *model.HADemoteSpec) { n.up = false }, "not up"},
		{"peer not connected", func(n *node, _ *model.HADemoteSpec) { n.connection = "Connecting" }, "not connected"},
		{"peer disk behind", func(n *node, _ *model.HADemoteSpec) { n.peerDisk = "Inconsistent" }, "peer's disk is Inconsistent"},
		{"peer already Primary", func(n *node, _ *model.HADemoteSpec) { n.peerRole = "Primary" }, "already Primary"},
		{"no limit", func(_ *node, s *model.HADemoteSpec) { s.FinalSyncTimeoutSec = 0 }, "out of range"},
		{"limit too long", func(_ *node, s *model.HADemoteSpec) { s.FinalSyncTimeoutSec = 1 << 40 }, "out of range"},
		{"bad resource", func(_ *node, s *model.HADemoteSpec) { s.Resource = "-x" }, "not a replication resource"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := servingNode(t)
			spec := demoteSpec()
			tc.prepare(n, &spec)
			_, err := n.configurer("ip-10-0-1-10").Demote(context.Background(), spec)
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal about %q", err, tc.want)
			}
			if n.ran("systemctl stop") || n.ran("drbdadm secondary") {
				t.Errorf("changed the node before refusing: %v", n.calls)
			}
		})
	}
}

// checkpoints counts a promotion's checkpoints and where in the commands each
// came, failing from the failAt'th one (1-based) when failAt is set.
type checkpoints struct {
	n      *node
	at     []int
	failAt int
}

var errStopped = errors.New("the framework asked for this job to stop")

func (cp *checkpoints) check(context.Context) error {
	cp.at = append(cp.at, len(cp.n.calls))
	if cp.failAt > 0 && len(cp.at) >= cp.failAt {
		return errStopped
	}
	return nil
}

func TestPromoteOfTheStandby(t *testing.T) {
	n := standbyNode(t)
	cp := &checkpoints{n: n}
	res, err := n.configurer("ip-10-0-2-10").Promote(context.Background(), promoteSpec(model.HAPeerConnected), cp.check)
	if err != nil {
		t.Fatal(err)
	}
	if n.ran("drbdadm primary --force") || n.ran("mkfs") {
		t.Fatalf("forced or formatted: %v", n.calls)
	}
	// Each change came right after a checkpoint, with only reads between.
	for i, cmd := range []string{"drbdadm primary " + testResource, "systemctl start -- " + mountUnit, "systemctl start -- " + testService} {
		at := n.callIndex(cmd)
		if at < 0 || len(cp.at) <= i || cp.at[i] > at {
			t.Fatalf("%s at %d, checkpoints at %v: %v", cmd, at, cp.at, n.calls)
		}
		for _, between := range n.calls[cp.at[i]:at] {
			if !strings.HasPrefix(between, "systemctl show") && !strings.HasPrefix(between, "blkid") {
				t.Errorf("%s ran between the checkpoint and %s", between, cmd)
			}
		}
	}
	if len(cp.at) != 3 {
		t.Errorf("%d checkpoints, want 3", len(cp.at))
	}
	for _, s := range []string{StepPromote, StepMount, StepStartService} {
		if !stepDone(t, res, s) {
			t.Errorf("%s not done", s)
		}
	}
	if res.Role != "Primary" || res.Disk != "UpToDate" {
		t.Errorf("ended as %s/%s", res.Role, res.Disk)
	}
}

func TestRepeatedPromoteRedoesNothing(t *testing.T) {
	n := servingNode(t)
	cp := &checkpoints{n: n}
	res, err := n.configurer("ip-10-0-2-10").Promote(context.Background(), promoteSpec(model.HAPeerConnected), cp.check)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{StepPromote, StepMount, StepStartService} {
		if stepDone(t, res, s) {
			t.Errorf("%s redone", s)
		}
	}
	if len(cp.at) != 0 || n.ran("drbdadm primary") || n.ran("systemctl start") {
		t.Errorf("changed a node already serving (%d checkpoints): %v", len(cp.at), n.calls)
	}
	if !n.ran("findmnt") {
		t.Error("an active mount was not checked")
	}
}

func TestPromoteWithAStoppedPeer(t *testing.T) {
	for _, peer := range []string{model.HAPeerFenced, model.HAPeerStopped} {
		t.Run(peer, func(t *testing.T) {
			n := standbyNode(t)
			n.connection = "Connecting"
			cp := &checkpoints{n: n}
			if _, err := n.configurer("ip-10-0-2-10").Promote(context.Background(), promoteSpec(peer), cp.check); err != nil {
				t.Fatal(err)
			}
			if n.role != "Primary" || n.units[testService].active != "active" || n.ran("drbdadm primary --force") {
				t.Errorf("node %s, service %s: %v", n.role, n.units[testService].active, n.calls)
			}
		})
	}
}

func TestPromoteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		peer    string
		prepare func(*node, *model.HAPromoteSpec)
		want    string
	}{
		{"resource down", model.HAPeerConnected, func(n *node, _ *model.HAPromoteSpec) { n.up = false }, "not up"},
		{"disk behind", model.HAPeerConnected, func(n *node, _ *model.HAPromoteSpec) { n.disk = "Outdated" }, "disk is Outdated"},
		{"peer Primary", model.HAPeerConnected, func(n *node, _ *model.HAPromoteSpec) { n.peerRole = "Primary" }, "peer is Primary"},
		{"connected peer not linked", model.HAPeerConnected, func(n *node, _ *model.HAPromoteSpec) { n.connection = "Connecting" }, "must be connected"},
		{"fenced peer linked", model.HAPeerFenced, func(*node, *model.HAPromoteSpec) {}, "recorded as fenced"},
		{"stopped peer linked", model.HAPeerStopped, func(*node, *model.HAPromoteSpec) {}, "recorded as stopped"},
		{"service triggered", model.HAPeerConnected, func(n *node, _ *model.HAPromoteSpec) {
			n.units[testService].triggeredBy = "ai-service.socket"
		}, "started by ai-service.socket"},
		{"service missing", model.HAPeerConnected, func(n *node, _ *model.HAPromoteSpec) { n.units[testService].load = "not-found" }, "is not-found"},
		{"never set up", model.HAPeerConnected, func(n *node, _ *model.HAPromoteSpec) { n.units[mountUnit].load = "not-found" }, "was not set up"},
		{"unknown peer", "gone", func(*node, *model.HAPromoteSpec) {}, "assume of its peer"},
		{"bad device", model.HAPeerConnected, func(_ *node, s *model.HAPromoteSpec) { s.Device = "/dev/sda" }, "not a /dev/drbdN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := standbyNode(t)
			spec := promoteSpec(tc.peer)
			tc.prepare(n, &spec)
			cp := &checkpoints{n: n}
			_, err := n.configurer("ip-10-0-2-10").Promote(context.Background(), spec, cp.check)
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal about %q", err, tc.want)
			}
			if len(cp.at) != 0 || n.ran("drbdadm primary") || n.ran("systemctl start") {
				t.Errorf("went on to change the node: %v", n.calls)
			}
		})
	}
}

func TestPromoteNeverFormats(t *testing.T) {
	for _, sig := range []string{"", "xfs"} {
		t.Run("volume holds "+orNothing(sig), func(t *testing.T) {
			n := standbyNode(t)
			n.volumeSig = sig
			cp := &checkpoints{n: n}
			_, err := n.configurer("ip-10-0-2-10").Promote(context.Background(), promoteSpec(model.HAPeerConnected), cp.check)
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "does not format") {
				t.Fatalf("err = %v", err)
			}
			if n.ran("mkfs") || n.ran("systemctl start") {
				t.Errorf("formatted or mounted: %v", n.calls)
			}
		})
	}
}

func TestPromoteChecksWhatIsMounted(t *testing.T) {
	n := standbyNode(t)
	n.units[mountUnit].active = "active"
	n.mountSource = "/dev/nvme2n1"
	cp := &checkpoints{n: n}
	_, err := n.configurer("ip-10-0-2-10").Promote(context.Background(), promoteSpec(model.HAPeerConnected), cp.check)
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "/dev/nvme2n1 is mounted at /data") {
		t.Fatalf("err = %v", err)
	}
	if n.ran("systemctl start") {
		t.Errorf("started the service over another device: %v", n.calls)
	}
}

func TestPromoteStopsAtACheckpoint(t *testing.T) {
	for _, tc := range []struct {
		failAt int
		ran    []string
		notRan []string
	}{
		{1, nil, []string{"drbdadm primary", "systemctl start"}},
		{2, []string{"drbdadm primary"}, []string{"systemctl start"}},
		{3, []string{"drbdadm primary", "systemctl start -- " + mountUnit}, []string{"systemctl start -- " + testService}},
	} {
		n := standbyNode(t)
		cp := &checkpoints{n: n, failAt: tc.failAt}
		_, err := n.configurer("ip-10-0-2-10").Promote(context.Background(), promoteSpec(model.HAPeerConnected), cp.check)
		if !errors.Is(err, errStopped) {
			t.Fatalf("checkpoint %d: err = %v", tc.failAt, err)
		}
		for _, c := range tc.ran {
			if !n.ran(c) {
				t.Errorf("checkpoint %d: %s not run", tc.failAt, c)
			}
		}
		for _, c := range tc.notRan {
			if n.ran(c) {
				t.Errorf("checkpoint %d: %s run after the framework said stop", tc.failAt, c)
			}
		}
	}
}

func TestPromoteWaitsForTheService(t *testing.T) {
	for _, tc := range []struct {
		name        string
		startsAs    string
		activeAfter int
		want        string // "" for success
	}{
		{"activating then active", "activating", 3, ""},
		{"fails", "failed", 0, "is failed after starting it"},
		{"never finishes starting", "activating", 1 << 20, "still activating"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := standbyNode(t)
			n.startsAs[testService], n.activeAfter = tc.startsAs, tc.activeAfter
			c := n.configurer("ip-10-0-2-10")
			withClock(c)
			cp := &checkpoints{n: n}
			_, err := c.Promote(context.Background(), promoteSpec(model.HAPeerConnected), cp.check)
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want a failure about %q", err, tc.want)
			}
		})
	}
}

func TestPromoteNeedsACheckpoint(t *testing.T) {
	n := standbyNode(t)
	if _, err := n.configurer("ip-10-0-2-10").Promote(context.Background(), promoteSpec(model.HAPeerConnected), nil); err == nil {
		t.Fatal("promoted without a way to check with the framework")
	}
	if len(n.calls) != 0 {
		t.Errorf("ran %v", n.calls)
	}
}
