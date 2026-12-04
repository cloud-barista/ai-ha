package ha

import (
	"fmt"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

// flowConflict judges a health report against the running flow of its group,
// and says why the flow must stop, or "" when nothing the report shows
// contradicts it.
//
// It is called with the group locked, after the report was recorded, so gs
// holds the report when recorded is set. A flow seen under the lock started
// before the report was recorded, whatever the report's own clock says.
//
// Only a recorded report's replication state is judged: the measurements of
// a report under another assignment, or under none, are not the node's in
// its current role, as everywhere else. A node the flow relies on being
// stopped is the exception: that it reports at all contradicts the record,
// and an agent that restarted reports first under no assignment.
//
// The evaluator does not do this. It leaves a group in an operation alone,
// and an operation must not carry on from one node becoming Primary while it
// relies on another being the only one.
func flowConflict(f Flow, gs GroupStatus, systemID string, r model.AgentHealthReq, recorded bool) string {
	n, ok := nodeOf(gs, systemID)
	if !ok {
		return ""
	}
	who := fmt.Sprintf("the %s (%s)", n.Role, n.SystemID)
	if f.Stopped == systemID {
		return who + ", recorded as stopped, reported to the framework"
	}
	if !recorded {
		return ""
	}
	rep := r.Replication
	if rep == nil || rep.Error != "" || rep.ResourceAbsent {
		return ""
	}
	promoted := promotes(f, gs) == systemID
	switch {
	case rep.Role == "Primary" && rep.PeerRole == "Primary":
		return who + " reports both itself and its peer Primary"
	case rep.PeerRole == "Primary" && promoted:
		return who + ", which this operation promotes, reports its peer Primary"
	case rep.Connection == drbdConnected && promoted && f.Stopped != "":
		// A failover's standby, or a resume's primary beside a stopped
		// standby, becomes Primary while connected only to a peer that is up.
		return who + ", which this operation promotes, reports the link connected to a peer recorded as stopped"
	case (f.Kind == FlowSwitchover || f.Kind == FlowResume || f.Kind == FlowRejoin) &&
		n.Role == RoleStandby && rep.Role == "Primary":
		// Before a switchover's roles switch the primary is the only one
		// that may be Primary, and after it the new primary. A failover's
		// standby is Primary on its way to serving.
		return who + " reports itself Primary"
	case f.Kind == FlowSwitchover && n.Role == RolePrimary && rep.PeerRole == "Primary":
		return who + " reports the standby Primary"
	case f.Kind == FlowRejoin && n.Role == RolePrimary && rep.Role != "Primary":
		// A Primary with data its peer lacks is never resynchronized over;
		// a Secondary may be.
		return fmt.Sprintf("%s reports itself %s: the rejoin relies on it staying Primary, so that the fenced node "+
			"cannot overwrite it", who, orUnknown(rep.Role))
	}
	return ""
}

// promotes returns the system the step a flow is on makes Primary, "" when
// the step makes none.
func promotes(f Flow, gs GroupStatus) string {
	switch {
	case f.Kind == FlowSetup && f.Step == 2:
		return gs.Primary.SystemID
	case f.Kind == FlowSwitchover && f.Step == 2:
		// The roles switched as the step was issued.
		return gs.Primary.SystemID
	case f.Kind == FlowFailover && f.Step == 1:
		// The roles switch only once it serves.
		return gs.Standby.SystemID
	case f.Kind == FlowResume && f.Step == 1:
		return gs.Primary.SystemID
	}
	return ""
}
