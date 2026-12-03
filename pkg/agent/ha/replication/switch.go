package replication

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/agent/ha/drbd"
	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

// StepConfirmFinalSync is a demotion's wait for the peer to hold every write.
// It is always reported done: the measurement is taken on every run.
const StepConfirmFinalSync = "confirm-final-sync"

// maxFinalSyncTimeout bounds what a demotion may be asked to wait for its
// peer. The framework asks for two minutes.
const maxFinalSyncTimeout = time.Hour

// serviceStartTimeout is how long a promotion waits for the service to become
// active once started.
const serviceStartTimeout = 30 * time.Second

// Steps of a rejoin.
const (
	StepDisconnect = "disconnect"
	StepConnect    = "connect"
)

// rejoinConnectTimeout is how long a fenced node waits for its link to come
// up once it connected, and for its link to go down once it disconnected.
const rejoinConnectTimeout = 30 * time.Second

// rejoinHandshakeWait is how long the primary watches its link once it
// connected. A fenced node already waiting meets it at once: on AWS the
// handshake came half a second after the connect, and a split-brain dropped the
// link within milliseconds of it.
const rejoinHandshakeWait = 5 * time.Second

// Demote steps this node down for a planned switch: the service stops, the
// volume is unmounted, the peer is seen to hold every write, and the resource
// becomes Secondary. Nothing is changed unless the peer is first seen
// connected, up to date and not Primary.
//
// A peer that does not catch up within the spec's limit fails the job with
// the service left stopped. Starting it again here would undo a step the
// operator may be in the middle of investigating; ha resume starts it.
func (c *Configurer) Demote(ctx context.Context, spec model.HADemoteSpec) (Result, error) {
	var rec record
	res, err := c.demote(ctx, spec, &rec)
	res.Steps = rec.steps
	return res, err
}

func (c *Configurer) demote(ctx context.Context, spec model.HADemoteSpec, rec *record) (Result, error) {
	if err := validateDemote(spec); err != nil {
		return Result{}, err
	}
	mountUnit, err := c.mountUnitName(ctx, spec.MountPoint)
	if err != nil {
		return Result{}, err
	}

	// Preflight: look before touching anything.
	up, st, err := c.resourceState(ctx, spec.Resource)
	if err != nil {
		return Result{}, err
	}
	switch {
	case !up:
		return Result{}, refuse("%s is not up on this node", spec.Resource)
	case st.Role != "Primary" && st.Role != "Secondary":
		return Result{}, refuse("the resource is %s here", orUnknown(st.Role))
	case st.Connection != "Connected":
		return Result{}, refuse("the peer is not connected (link %s): it could not take the last writes", orUnknown(st.Connection))
	case st.PeerDisk != "UpToDate":
		return Result{}, refuse("the peer's disk is %s: it must be up to date to take over", orUnknown(st.PeerDisk))
	case st.PeerRole == "Primary":
		return Result{}, refuse("the peer is already Primary")
	}

	for _, u := range []struct{ unit, step string }{
		{spec.ServiceUnit, StepStopService}, {mountUnit, StepUnmount},
	} {
		us, err := c.unit(ctx, u.unit)
		if err != nil {
			return Result{}, err
		}
		if us.running() {
			if _, err := c.runner.Run(ctx, "systemctl", "stop", "--", u.unit); err != nil {
				return Result{}, fmt.Errorf("stop %s: %w", u.unit, err)
			}
		}
		rec.add(u.step, us.running())
	}

	var res Result
	st, err = c.waitFinalSync(ctx, spec.Resource, time.Duration(spec.FinalSyncTimeoutSec)*time.Second)
	res.FinalSync = &model.HAFinalSync{
		Connection: st.Connection, Replication: st.Replication,
		Disk: st.Disk, PeerDisk: st.PeerDisk, OutOfSyncBytes: st.OutOfSyncBytes,
	}
	if err != nil {
		return res, err
	}
	rec.add(StepConfirmFinalSync, true)

	if st.Role == "Primary" {
		if _, err := c.runner.Run(ctx, "drbdadm", "secondary", spec.Resource); err != nil {
			return res, fmt.Errorf("step down: %w", err)
		}
	}
	rec.add(StepDemote, st.Role == "Primary")

	if st, err = c.status.Status(ctx, spec.Resource); err != nil {
		return res, err
	}
	res.Role, res.Disk = st.Role, st.Disk
	if st.Role != "Secondary" {
		return res, fmt.Errorf("the resource is %s after stepping down", orUnknown(st.Role))
	}
	return res, nil
}

// finalSync reports a state in which the peer holds every write: linked,
// both disks up to date, and nothing measured out of sync. An amount that was
// not measured is not zero.
func finalSync(st drbd.Status) bool {
	return st.Connection == "Connected" && st.Replication == "Established" &&
		st.Disk == "UpToDate" && st.PeerDisk == "UpToDate" &&
		st.OutOfSyncBytes != nil && *st.OutOfSyncBytes == 0
}

// waitFinalSync waits for finalSync, and returns the last state it read
// either way.
func (c *Configurer) waitFinalSync(ctx context.Context, resource string, timeout time.Duration) (drbd.Status, error) {
	deadline := c.now().Add(timeout)
	for {
		st, err := c.status.Status(ctx, resource)
		if err != nil {
			return st, err
		}
		if finalSync(st) {
			return st, nil
		}
		if c.now().After(deadline) {
			oos := "not measured"
			if st.OutOfSyncBytes != nil {
				oos = fmt.Sprintf("%d bytes", *st.OutOfSyncBytes)
			}
			return st, fmt.Errorf("the peer did not catch up within %s (link %s, replication %s, disks %s/%s, out of sync %s): "+
				"the service is left stopped", timeout, orUnknown(st.Connection), orUnknown(st.Replication),
				orUnknown(st.Disk), orUnknown(st.PeerDisk), oos)
		}
		if err := c.sleep(ctx, pollInterval); err != nil {
			return st, err
		}
	}
}

// Promote makes this node the primary: the resource becomes Primary without
// forcing it, the volume is mounted and the service started. It never formats;
// setup does that once.
//
// checkpoint is called right before each step that changes the node, and the
// step is not taken when it returns an error: the framework may have stopped
// the operation since the job started.
func (c *Configurer) Promote(ctx context.Context, spec model.HAPromoteSpec, checkpoint func(context.Context) error) (Result, error) {
	var rec record
	res, err := c.promote(ctx, spec, checkpoint, &rec)
	res.Steps = rec.steps
	return res, err
}

func (c *Configurer) promote(ctx context.Context, spec model.HAPromoteSpec, checkpoint func(context.Context) error, rec *record) (Result, error) {
	if checkpoint == nil {
		return Result{}, errors.New("a promotion needs a way to check with the framework before each step")
	}
	if err := validatePromote(spec); err != nil {
		return Result{}, err
	}
	mountUnit, err := c.mountUnitName(ctx, spec.MountPoint)
	if err != nil {
		return Result{}, err
	}

	// Preflight: look before touching anything.
	svc, err := c.unit(ctx, spec.ServiceUnit)
	if err != nil {
		return Result{}, err
	}
	switch {
	case svc.LoadState != "loaded":
		return Result{}, refuse("service %s is %s on this node", spec.ServiceUnit, orUnknown(svc.LoadState))
	case svc.TriggeredBy != "":
		return Result{}, refuse("service %s is started by %s, which would start it on a node that is not primary: "+
			"remove that trigger first", spec.ServiceUnit, svc.TriggeredBy)
	}
	mnt, err := c.unit(ctx, mountUnit)
	if err != nil {
		return Result{}, err
	}
	if mnt.LoadState != "loaded" {
		return Result{}, refuse("the mount unit %s is %s: replication was not set up on this node", mountUnit, orUnknown(mnt.LoadState))
	}
	up, st, err := c.resourceState(ctx, spec.Resource)
	if err != nil {
		return Result{}, err
	}
	switch {
	case !up:
		return Result{}, refuse("%s is not up on this node", spec.Resource)
	case st.Disk != "UpToDate":
		return Result{}, refuse("this node's disk is %s: only an up-to-date disk is promoted", orUnknown(st.Disk))
	case st.PeerRole == "Primary":
		return Result{}, refuse("the peer is Primary")
	case spec.Peer == model.HAPeerConnected && (st.Connection != "Connected" || st.PeerRole != "Secondary"):
		return Result{}, refuse("the peer must be connected and Secondary (link %s, peer %s)",
			orUnknown(st.Connection), orUnknown(st.PeerRole))
	case spec.Peer != model.HAPeerConnected && st.Connection == "Connected":
		return Result{}, refuse("the peer is connected, but it was recorded as %s: stop it first", spec.Peer)
	}

	if st.Role != "Primary" {
		if err := checkpoint(ctx); err != nil {
			return Result{}, fmt.Errorf("before promoting: %w", err)
		}
		if _, err := c.runner.Run(ctx, "drbdadm", "primary", spec.Resource); err != nil {
			return Result{}, fmt.Errorf("promote: %w", err)
		}
	}
	rec.add(StepPromote, st.Role != "Primary")

	fsType, err := c.signature(ctx, spec.Device)
	if err != nil {
		return Result{}, err
	}
	if fsType != "ext4" {
		return Result{}, refuse("the replicated volume holds %s, not ext4: a promotion does not format it",
			orNothing(fsType))
	}

	if mnt.running() {
		if err := c.checkMounted(ctx, spec.MountPoint, spec.Device); err != nil {
			return Result{}, err
		}
	} else {
		if err := checkpoint(ctx); err != nil {
			return Result{}, fmt.Errorf("before mounting: %w", err)
		}
		if _, err := c.runner.Run(ctx, "systemctl", "start", "--", mountUnit); err != nil {
			return Result{}, fmt.Errorf("mount the replicated volume: %w", err)
		}
	}
	rec.add(StepMount, !mnt.running())

	if svc, err = c.unit(ctx, spec.ServiceUnit); err != nil {
		return Result{}, err
	}
	if !svc.running() {
		if err := checkpoint(ctx); err != nil {
			return Result{}, fmt.Errorf("before starting %s: %w", spec.ServiceUnit, err)
		}
		if _, err := c.runner.Run(ctx, "systemctl", "start", "--", spec.ServiceUnit); err != nil {
			return Result{}, fmt.Errorf("start %s: %w", spec.ServiceUnit, err)
		}
	}
	rec.add(StepStartService, !svc.running())
	if err := c.waitActive(ctx, spec.ServiceUnit); err != nil {
		return Result{}, err
	}

	if st, err = c.status.Status(ctx, spec.Resource); err != nil {
		return Result{}, err
	}
	return Result{Role: st.Role, Disk: st.Disk}, nil
}

// checkMounted checks that what is mounted at mountPoint is device. A mount
// unit can be active over another device, mounted there by hand.
func (c *Configurer) checkMounted(ctx context.Context, mountPoint, device string) error {
	out, err := c.runner.Run(ctx, "findmnt", "--noheadings", "--output", "SOURCE", "--mountpoint", mountPoint)
	if err != nil {
		return fmt.Errorf("read what is mounted at %s: %w", mountPoint, err)
	}
	if src := strings.TrimSpace(string(out)); src != device {
		return refuse("%s is mounted at %s, not the replicated volume %s", orNothing(src), mountPoint, device)
	}
	return nil
}

// waitActive waits for a started unit to become active.
func (c *Configurer) waitActive(ctx context.Context, unit string) error {
	deadline := c.now().Add(serviceStartTimeout)
	for {
		u, err := c.unit(ctx, unit)
		if err != nil {
			return err
		}
		switch u.ActiveState {
		case "active":
			return nil
		case "activating", "reloading", "refreshing":
		default:
			return fmt.Errorf("%s is %s after starting it", unit, orUnknown(u.ActiveState))
		}
		if c.now().After(deadline) {
			return fmt.Errorf("%s is still %s %s after starting it", unit, u.ActiveState, serviceStartTimeout)
		}
		if err := c.sleep(ctx, pollInterval); err != nil {
			return err
		}
	}
}

// Rejoin brings a fenced node back as the standby by an ordinary connection. On
// the survivor, the primary, it only makes sure the resource waits for its
// peer. On the victim, the fenced node, it connects to the primary, and the
// resynchronization DRBD chooses brings it up to date.
//
// Nothing is ever discarded. A fenced node that wrote on its own since is
// refused a connection by DRBD and stays StandAlone; the job then fails, for
// an operator to read the kernel log and resolve the split-brain by hand.
func (c *Configurer) Rejoin(ctx context.Context, spec model.HARejoinSpec) (Result, error) {
	var rec record
	res, err := c.rejoin(ctx, spec, &rec)
	res.Steps = rec.steps
	return res, err
}

func (c *Configurer) rejoin(ctx context.Context, spec model.HARejoinSpec, rec *record) (Result, error) {
	if err := validateRejoin(spec); err != nil {
		return Result{}, err
	}
	up, st, err := c.resourceState(ctx, spec.Resource)
	if err != nil {
		return Result{}, err
	}
	if !up {
		return Result{}, refuse("%s is not up on this node", spec.Resource)
	}
	if spec.Side == model.HARejoinSurvivor {
		st, err = c.rejoinSurvivor(ctx, spec, st, rec)
	} else {
		st, err = c.rejoinVictim(ctx, spec, st, rec)
	}
	return Result{Role: st.Role, Disk: st.Disk, Connection: st.Connection}, err
}

// rejoinSurvivor has the primary wait for its peer. It must be Primary: a
// Primary with data its peer lacks is never made the target of a
// resynchronization (DRBD drops the connection instead), so the fenced node
// can never overwrite it.
//
// A fenced node that wrote on its own may go on waiting for the primary after
// the split-brain DRBD found when it started, or be left StandAlone with it:
// which depends on the order the two nodes drop the link. If it waits,
// connecting the primary meets it straight away, and DRBD finds the
// split-brain again and drops the link, which leaves the primary StandAlone.
// So once it connected, the primary watches its link for a moment: StandAlone
// fails the job, here, where the kernel log shows why, rather than leaving the
// fenced node's step to wait out its limit on a peer that will not take it. A
// fenced node left StandAlone is not met: the link stays Connecting, this step
// ends, and the fenced node's own connect fails on the split-brain.
func (c *Configurer) rejoinSurvivor(ctx context.Context, spec model.HARejoinSpec, st drbd.Status, rec *record) (drbd.Status, error) {
	if st.Role != "Primary" {
		return st, refuse("this node is %s: only a Primary takes a fenced peer back, so that the peer cannot overwrite it",
			orUnknown(st.Role))
	}
	standAlone := st.Connection == "StandAlone"
	if standAlone {
		if _, err := c.runner.Run(ctx, "drbdadm", "connect", spec.Resource); err != nil {
			return st, fmt.Errorf("wait for the peer: %w", err)
		}
	}
	rec.add(StepConnect, standAlone)
	if !standAlone {
		return c.status.Status(ctx, spec.Resource)
	}
	deadline := c.now().Add(rejoinHandshakeWait)
	for {
		st, err := c.status.Status(ctx, spec.Resource)
		if err != nil {
			return st, err
		}
		switch {
		case st.Connection == "StandAlone":
			return st, fmt.Errorf("%s went StandAlone right after connecting to the fenced peer; if the kernel log "+
				"shows a split-brain, resolve it by hand and request rejoin again", c.nodeName())
		// DRBD commits Connected only after the handshake found no
		// split-brain. A link still Connecting has met no peer yet.
		case st.Connection == "Connected", c.now().After(deadline):
			return st, nil
		}
		if err := c.sleep(ctx, pollInterval); err != nil {
			return st, err
		}
	}
}

// rejoinVictim connects the fenced node to the primary. A link that is up is
// left up: DRBD is bringing the node up to date already, or has.
func (c *Configurer) rejoinVictim(ctx context.Context, spec model.HARejoinSpec, st drbd.Status, rec *record) (drbd.Status, error) {
	// Preflight: look before touching anything.
	if st.Role == "Primary" {
		return st, refuse("this node is Primary: someone promoted it by hand, and whether to discard what it wrote " +
			"is not a job's to decide")
	}
	svc, err := c.unit(ctx, spec.ServiceUnit)
	if err != nil {
		return st, err
	}
	if svc.running() {
		return st, refuse("service %s is %s on this node, which is not mounted: it writes elsewhere; stop it first",
			spec.ServiceUnit, svc.ActiveState)
	}

	// Down first, so that the connection below is a new one. The link is
	// read again right before each move: one that came up since is not
	// taken down.
	disconnected := false
	deadline := c.now().Add(rejoinConnectTimeout)
	for {
		if st, err = c.status.Status(ctx, spec.Resource); err != nil {
			return st, err
		}
		if st.Connection == "StandAlone" {
			break
		}
		switch {
		case st.Connection == "Connected":
			rec.add(StepDisconnect, false)
			rec.add(StepConnect, false)
			return st, nil
		case st.Connection != "Disconnecting" && !disconnected:
			if _, err := c.runner.Run(ctx, "drbdadm", "disconnect", spec.Resource); err != nil {
				return st, fmt.Errorf("disconnect: %w", err)
			}
			disconnected = true
			continue
		case c.now().After(deadline):
			return st, fmt.Errorf("the link is still %s %s after disconnecting", orUnknown(st.Connection), rejoinConnectTimeout)
		}
		if err := c.sleep(ctx, pollInterval); err != nil {
			return st, err
		}
	}
	rec.add(StepDisconnect, disconnected)

	if _, err := c.runner.Run(ctx, "drbdadm", "connect", spec.Resource); err != nil {
		return st, fmt.Errorf("connect: %w", err)
	}
	rec.add(StepConnect, true)
	deadline = c.now().Add(rejoinConnectTimeout)
	for {
		if st, err = c.status.Status(ctx, spec.Resource); err != nil {
			return st, err
		}
		switch {
		case st.Connection == "Connected":
			return st, nil
		// Refused at the handshake: it will not come up on its own.
		case st.Connection == "StandAlone", c.now().After(deadline):
			return st, fmt.Errorf("%s did not connect (%s); if the kernel log shows a split-brain, resolve it by hand "+
				"and request rejoin again", c.nodeName(), orUnknown(st.Connection))
		}
		if err := c.sleep(ctx, pollInterval); err != nil {
			return st, err
		}
	}
}

// nodeName names this node for a message: its host name, as the operator
// knows it.
func (c *Configurer) nodeName() string {
	if h, err := c.hostname(); err == nil && h != "" {
		return h
	}
	return "this node"
}

func validateRejoin(spec model.HARejoinSpec) error {
	if err := validateCommon(spec.Resource, spec.MountPoint, spec.ServiceUnit); err != nil {
		return err
	}
	if spec.Side != model.HARejoinSurvivor && spec.Side != model.HARejoinVictim {
		return refuse("%q is not a side of a rejoin", spec.Side)
	}
	return nil
}

func validateDemote(spec model.HADemoteSpec) error {
	if err := validateCommon(spec.Resource, spec.MountPoint, spec.ServiceUnit); err != nil {
		return err
	}
	if spec.FinalSyncTimeoutSec < 1 || spec.FinalSyncTimeoutSec > int(maxFinalSyncTimeout/time.Second) {
		return refuse("the final synchronization limit %ds is out of range", spec.FinalSyncTimeoutSec)
	}
	return nil
}

func validatePromote(spec model.HAPromoteSpec) error {
	if err := validateCommon(spec.Resource, spec.MountPoint, spec.ServiceUnit); err != nil {
		return err
	}
	switch {
	case !devicePattern.MatchString(spec.Device):
		return refuse("the replicated device %q is not a /dev/drbdN path", spec.Device)
	case spec.Peer != model.HAPeerConnected && spec.Peer != model.HAPeerFenced && spec.Peer != model.HAPeerStopped:
		return refuse("%q is not what a promotion can assume of its peer", spec.Peer)
	}
	return nil
}

func orNothing(s string) string {
	if s == "" {
		return "nothing"
	}
	return s
}
