package replication

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

func rejoinSpec(side string) model.HARejoinSpec {
	return model.HARejoinSpec{
		FlowID: "4d5e6f7a8b9c0d1e", Step: 1, Resource: testResource,
		MountPoint: "/data", ServiceUnit: testService, Side: side,
	}
}

// survivorNode is a primary whose peer was fenced: still serving, alone.
func survivorNode(t *testing.T, link string) *node {
	n := servingNode(t)
	n.connection = link
	return n
}

// victimNode is a fenced node started again: up as Secondary, the service not
// started, the link wherever the boot left it.
func victimNode(t *testing.T, link string) *node {
	n := standbyNode(t)
	n.connection = link
	return n
}

// neverDiscards fails the test if a rejoin asked DRBD to throw data away.
func neverDiscards(t *testing.T, n *node) {
	t.Helper()
	for _, c := range n.calls {
		if strings.Contains(c, "discard") {
			t.Errorf("ran %q", c)
		}
	}
}

func TestRejoinSurvivorWaitsForItsPeer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		link      string
		onConnect string // the link once connected, Connected when empty
		connect   bool
		want      string
	}{
		{name: "standing alone", link: "StandAlone", connect: true, want: "Connected"},
		// The fenced node is not up yet: nothing to meet within the watch.
		{name: "standing alone, no peer yet", link: "StandAlone", onConnect: "Connecting", connect: true, want: "Connecting"},
		{name: "waiting already", link: "Connecting", want: "Connecting"},
		{name: "connected", link: "Connected", want: "Connected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := survivorNode(t, tc.link)
			n.onConnect = tc.onConnect
			c := n.configurer("ip-10-0-2-10")
			withClock(c)
			res, err := c.Rejoin(context.Background(), rejoinSpec(model.HARejoinSurvivor))
			if err != nil {
				t.Fatal(err)
			}
			if got := stepDone(t, res, StepConnect); got != tc.connect {
				t.Errorf("connect done = %v, want %v", got, tc.connect)
			}
			if n.ran("drbdadm connect") != tc.connect || n.ran("drbdadm disconnect") {
				t.Errorf("calls %v", n.calls)
			}
			if res.Role != "Primary" || res.Connection != tc.want {
				t.Errorf("ended as %s, link %s; want Primary, %s", res.Role, res.Connection, tc.want)
			}
			if n.ran("systemctl") {
				t.Errorf("touched the service of the primary: %v", n.calls)
			}
		})
	}
}

// A fenced node that wrote on its own waits for the primary after the
// split-brain DRBD found at its start. Connecting the primary meets it, and
// DRBD drops the link again: the primary's step fails, where the kernel log
// shows the split-brain, and nothing is discarded.
func TestRejoinSurvivorRefusedAtTheHandshakeFails(t *testing.T) {
	n := survivorNode(t, "StandAlone")
	n.onConnect, n.standAloneAfter = "Connecting", 2
	c := n.configurer("ip-10-0-2-10")
	withClock(c)
	res, err := c.Rejoin(context.Background(), rejoinSpec(model.HARejoinSurvivor))
	if err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want a failure after connecting", err)
	}
	want := "ip-10-0-2-10 went StandAlone right after connecting to the fenced peer; if the kernel log shows a split-brain"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}
	if !stepDone(t, res, StepConnect) {
		t.Error("connect not reported done")
	}
	if res.Role != "Primary" || res.Connection != "StandAlone" {
		t.Errorf("result %s, link %s", res.Role, res.Connection)
	}
	if strings.Count(strings.Join(n.calls, "\n"), "drbdadm connect") != 1 || n.ran("drbdadm disconnect") {
		t.Errorf("calls %v", n.calls)
	}
	if n.ran("systemctl") {
		t.Errorf("touched the service of the primary: %v", n.calls)
	}
	neverDiscards(t, n)
}

func TestRejoinSurvivorMustBePrimary(t *testing.T) {
	n := survivorNode(t, "StandAlone")
	n.role = "Secondary"
	_, err := n.configurer("ip-10-0-2-10").Rejoin(context.Background(), rejoinSpec(model.HARejoinSurvivor))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "only a Primary takes a fenced peer back") {
		t.Fatalf("err = %v", err)
	}
	if n.ran("drbdadm") {
		t.Errorf("changed the node: %v", n.calls)
	}
}

func TestRejoinVictimConnects(t *testing.T) {
	for _, tc := range []struct {
		name       string
		link       string
		prepare    func(*node)
		disconnect bool // ran and reported done
		connect    bool
	}{
		{name: "standing alone", link: "StandAlone", connect: true},
		{name: "waiting for a peer", link: "Connecting", disconnect: true, connect: true},
		{name: "going down", link: "Disconnecting", prepare: func(n *node) { n.standAloneAfter = 3 }, connect: true},
		// DRBD connected on its own and brings the node up to date: left as it is.
		{name: "connected", link: "Connected"},
		// The link comes up between the first look and the second: not taken down.
		{name: "connected meanwhile", link: "Connecting", prepare: func(n *node) { n.connectAfter = 2 }},
		{name: "connecting slowly", link: "StandAlone", prepare: func(n *node) {
			n.onConnect, n.connectAfter = "Connecting", 3
		}, connect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := victimNode(t, tc.link)
			if tc.prepare != nil {
				tc.prepare(n)
			}
			c := n.configurer("ip-10-0-1-10")
			withClock(c)
			res, err := c.Rejoin(context.Background(), rejoinSpec(model.HARejoinVictim))
			if err != nil {
				t.Fatal(err)
			}
			if got := stepDone(t, res, StepDisconnect); got != tc.disconnect {
				t.Errorf("disconnect done = %v, want %v", got, tc.disconnect)
			}
			if got := stepDone(t, res, StepConnect); got != tc.connect {
				t.Errorf("connect done = %v, want %v", got, tc.connect)
			}
			if n.ran("drbdadm disconnect") != tc.disconnect || n.ran("drbdadm connect") != tc.connect {
				t.Errorf("calls %v", n.calls)
			}
			if tc.disconnect && n.callIndex("drbdadm connect") < n.callIndex("drbdadm disconnect") {
				t.Errorf("connected before disconnecting: %v", n.calls)
			}
			if res.Role != "Secondary" || res.Connection != "Connected" {
				t.Errorf("ended as %s, link %s", res.Role, res.Connection)
			}
			if n.ran("systemctl start") || n.ran("drbdadm primary") {
				t.Errorf("started serving on the fenced node: %v", n.calls)
			}
			neverDiscards(t, n)
		})
	}
}

func TestRejoinVictimThatDoesNotConnectKeepsItsData(t *testing.T) {
	for _, tc := range []struct {
		name  string
		link  string // after "drbdadm connect"
		looks int    // status reads after connecting, 0 for until the limit
	}{
		// What DRBD leaves after a split-brain it does not resolve. It does
		// not come up on its own: no point waiting.
		{"refused at the handshake", "StandAlone", 1},
		{"never reaching the peer", "Connecting", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := victimNode(t, "StandAlone")
			n.onConnect = tc.link
			c := n.configurer("ip-10-0-1-10")
			withClock(c)
			res, err := c.Rejoin(context.Background(), rejoinSpec(model.HARejoinVictim))
			if err == nil || errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want a failure after connecting", err)
			}
			want := "ip-10-0-1-10 did not connect (" + tc.link + "); if the kernel log shows a split-brain"
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want %q", err, want)
			}
			if res.Connection != tc.link || res.Role != "Secondary" {
				t.Errorf("result %s, link %s", res.Role, res.Connection)
			}
			if strings.Count(strings.Join(n.calls, "\n"), "drbdadm connect") != 1 {
				t.Errorf("connected more than once: %v", n.calls)
			}
			looks := 0
			for _, c := range n.calls[n.callIndex("drbdadm connect"):] {
				if c == "drbdsetup status --json "+testResource {
					looks++
				}
			}
			if (tc.looks == 0 && looks < 2) || (tc.looks > 0 && looks != tc.looks) {
				t.Errorf("looked at the link %d times after connecting", looks)
			}
			neverDiscards(t, n)
		})
	}
}

func TestRejoinVictimGivesUpOnALinkThatDoesNotGoDown(t *testing.T) {
	n := victimNode(t, "Disconnecting")
	c := n.configurer("ip-10-0-1-10")
	withClock(c)
	_, err := c.Rejoin(context.Background(), rejoinSpec(model.HARejoinVictim))
	if err == nil || !strings.Contains(err.Error(), "still Disconnecting") {
		t.Fatalf("err = %v", err)
	}
	if n.ran("drbdadm") {
		t.Errorf("calls %v", n.calls)
	}
}

func TestRejoinVictimRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*node)
		want    string
	}{
		{"promoted by hand", func(n *node) { n.role = "Primary" }, "this node is Primary"},
		{"service running", func(n *node) { n.units[testService].active = "active" }, "service " + testService + " is active"},
		{"not up", func(n *node) { n.up = false }, "is not up on this node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := victimNode(t, "StandAlone")
			tc.prepare(n)
			_, err := n.configurer("ip-10-0-1-10").Rejoin(context.Background(), rejoinSpec(model.HARejoinVictim))
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal with %q", err, tc.want)
			}
			if n.ran("drbdadm") || n.ran("systemctl stop") || n.ran("systemctl start") {
				t.Errorf("changed the node: %v", n.calls)
			}
		})
	}
}

func TestRejoinRefusesAnUnknownSide(t *testing.T) {
	n := victimNode(t, "StandAlone")
	_, err := n.configurer("ip-10-0-1-10").Rejoin(context.Background(), rejoinSpec("both"))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "is not a side of a rejoin") {
		t.Fatalf("err = %v", err)
	}
	if len(n.calls) != 0 {
		t.Errorf("calls %v", n.calls)
	}
}
