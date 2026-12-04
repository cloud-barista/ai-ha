package cmd

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/cloud-barista/ai-ha/pkg/framework/ha"
	"github.com/cloud-barista/ai-ha/pkg/framework/job"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

var (
	haCreateSpec       ha.GroupSpec
	haCreateMaxLatency time.Duration
	haEventsAfter      int64
	haEventsLimit      int
	haSetupOptions     ha.SetupOptions
	haSwitchApproval   model.HAApproval
	haFailoverOptions  ha.FailoverOptions
	haResumeStopped    ha.StopRecord
)

var haCmd = &cobra.Command{
	Use:   "ha",
	Short: "Manage HA (redundancy) groups",
	Long: `An HA group pairs a primary and a standby system around one replicated data
volume and the service that runs on it.

Both systems' agents report their health; the framework judges the pair as ok,
attention or error with the reasons, and records every change as an event of
the group. Registering a group configures nothing on the nodes: it tells their
agents what to check.`,
}

var haCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Register an HA group",
	Long: `Register an HA group of two enrolled systems.

Nothing is configured on the nodes. Their agents learn their roles and what to
check from the answer to their next health report, and the group stays
"registered" until replication is set up.

--primary-disk and --standby-disk are the nodes' data disks, for a group whose
replication "ha setup" configures. Give each as the /dev/disk/by-id path the
system's inventory lists ("aiha-framework agent inventory <systemId>"): a
kernel name such as /dev/sdb can name another disk after a reboot. Setup
formats the primary's disk, so it must be a new, empty one.

--resource instead adopts a replication resource that already exists, such as
one set up by hand. Such a group is monitored but not set up: give either the
disks or --resource, not both.

--address values are the nodes' private IP addresses: the standby probes the
primary's service there, and replication uses them.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		svc, err := newHAService(pool, nil)
		if err != nil {
			return err
		}
		spec := haCreateSpec
		spec.Service.MaxHealthLatencyMs = int(haCreateMaxLatency / time.Millisecond)

		gs, err := svc.Create(ctx, spec, "cli")
		if err != nil {
			return err
		}
		log.Info().Str("groupId", gs.GroupID).Str("name", gs.Name).
			Str("primarySystemId", gs.Primary.SystemID).Str("standbySystemId", gs.Standby.SystemID).
			Msg("HA group registered")
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Registered HA group %s (%s): primary %s, standby %s, resource %s\n",
			gs.Name, gs.GroupID, gs.Primary.SystemID, gs.Standby.SystemID, gs.Resource.Name)
		fmt.Fprintf(out, "Its agents start checking on their next health report, within %s.\n"+
			"Follow it with \"aiha-framework ha status %s\".\n",
			svc.Timings().ReportInterval, gs.Name)
		if gs.Primary.Disk != "" {
			fmt.Fprintf(out, "Set its replication up with \"aiha-framework ha setup %s\" once both nodes report.\n", gs.Name)
		}
		return nil
	},
}

var haSetupCmd = &cobra.Command{
	Use:   "setup <group>",
	Short: "Set up an HA group's replication",
	Long: `Set up replication on a registered HA group, without logging in to its nodes.

The standby's side is configured first. Once its agent reports the resource up
as Secondary, the primary's side is configured: it is promoted, its data disk
is formatted and mounted, and the service is started there. The group is
"configuring" until then and "syncing" while the standby catches up; it becomes
"protected" when the two are in sync and the service is healthy.

Each node does only what is not already so: a disk that already carries
replication metadata is not initialized again, and a volume that already holds
a filesystem is not formatted again. A setup that failed can be asked for again
once its error is acknowledged ("ha acknowledge").

A data disk must be empty: no filesystem, partition table or other signature,
and its first and last MiB all zeros. A disk with no signature that still holds
data is refused, unless --overwrite-disk is given: then what is on it is
written over. A disk with a signature is refused either way.

The nodes' service is disabled from starting at boot and made to require the
replicated mount, so that it cannot write to the root filesystem's mount
point on a node that is not primary. It must be stopped when setup starts.

Requires AIHA_FRAMEWORK_SECRET_KEY_FILE: the peers' shared secret is made here
and kept encrypted.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return startHAFlow(cmd, args[0], ha.FlowSetup)
	},
}

var haTeardownCmd = &cobra.Command{
	Use:   "teardown <group>",
	Short: "Remove an HA group's replication",
	Long: `Remove replication from an HA group: on the primary, stop the service,
unmount the volume, step down and take the resource down; then the same on the
standby. The resource file and the units setup wrote are removed. The data and
the replication metadata stay on the disks: erasing them is a manual step.
The group returns to "registered".

The service is left stopped and disabled.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return startHAFlow(cmd, args[0], ha.FlowTeardown)
	},
}

var haAcknowledgeCmd = &cobra.Command{
	Use:   "acknowledge <group>",
	Short: "Clear an HA group's error after checking its nodes",
	Long: `Clear an HA group's error.

It is refused while an HA job of the group has not ended, or while the standby
reports itself primary. A group whose last setup or teardown failed returns to
"registered", from where either can be asked for again; any other error, such
as two primaries, returns the group to "degraded" for the evaluator to judge.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		flows, err := newFlowService(pool, nil)
		if err != nil {
			return err
		}
		gs, err := flows.Acknowledge(ctx, args[0], "cli")
		if err != nil {
			return err
		}
		log.Info().Str("groupId", gs.GroupID).Str("state", string(gs.State)).Msg("HA group error acknowledged")
		fmt.Fprintf(cmd.OutOrStdout(), "Acknowledged: %s (%s) is now %s\n", gs.Name, gs.GroupID, gs.State)
		return nil
	},
}

var haSwitchoverCmd = &cobra.Command{
	Use:   "switchover <group>",
	Short: "Move an HA group's service to its standby, as planned",
	Long: `Switch a protected HA group's roles: the standby becomes the primary.

On the primary, the service is stopped and the volume unmounted; once the
standby is seen to hold every write, the primary steps down to Secondary. The
roles then switch, and the new primary is promoted, mounts the volume and
starts the service. Clients are not repointed: the operation's message says
where the service now runs.

It starts only from "protected", with both nodes reporting the pair in sync and
their agents able to run the jobs. If the standby does not catch up within two
minutes of the service stopping, the switch fails with the service left
stopped and the roles unchanged; acknowledge the error and start the service
again with "ha resume" once the cause is fixed.

The group is "switching" until the new primary serves, then "degraded" until
both nodes report the pair in sync under their new roles.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		flows, err := newFlowService(pool, nil)
		if err != nil {
			return err
		}
		gs, flow, err := flows.Switchover(ctx, args[0], "cli", haSwitchApproval)
		if err != nil {
			return err
		}
		log.Info().Str("groupId", gs.GroupID).Str("flowId", flow.FlowID).Str("kind", string(flow.Kind)).
			Str("fromPrimary", gs.Primary.SystemID).Str("toPrimary", gs.Standby.SystemID).Msg("HA operation started")
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Started switchover %s on %s (%s): the primary %s stops the service and steps down (job %s), "+
			"then the standby %s is promoted.\n", flow.FlowID, gs.Name, gs.GroupID, gs.Primary.SystemID,
			flow.Jobs[0].JobID, gs.Standby.SystemID)
		fmt.Fprintf(out, "Follow it with \"aiha-framework ha status %s\".\n", gs.Name)
		return nil
	},
}

var haFailoverCmd = &cobra.Command{
	Use:   "failover <group>",
	Short: "Promote an HA group's standby after its primary was stopped",
	Long: `Promote the standby of an HA group whose primary failed, once you have
stopped the primary's instance yourself: the framework never stops it.

Give the instance you stopped and how (stop or terminate). The primary is
recorded as fenced as the failover starts, and the standby is promoted, mounts
the volume and starts the service. Once it serves, the roles switch: the old
primary is the fenced standby until "ha rejoin" brings it back. Clients are not
repointed: the operation's message says where the service now runs.

Nothing shows the standby holds the primary's last writes, so the loss of
writes after the last sync observed must be accepted, and that time is printed
first. It starts only from "failover_pending", and is refused while the
primary still contacts the framework or the standby sees the link to it up:
both mean it is not stopped. A failover that failed is asked again with the
same instance, from "error", "degraded" or "failover_pending", once the
standby has reported since.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		svc, err := newHAService(pool, nil)
		if err != nil {
			return err
		}
		flows, err := newFlowService(pool, nil)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		before, err := svc.Get(ctx, args[0])
		if err != nil {
			return err
		}
		if before.LastSyncConfirmedAt == nil {
			fmt.Fprintln(out, "Last sync observed never; any write may be lost")
		} else {
			fmt.Fprintf(out, "Last sync observed %s; writes after it may be lost\n", ago(before.LastSyncConfirmedAt, before.Now))
		}
		gs, flow, err := flows.Failover(ctx, args[0], "cli", haSwitchApproval, haFailoverOptions)
		if err != nil {
			return err
		}
		log.Info().Str("groupId", gs.GroupID).Str("flowId", flow.FlowID).Str("kind", string(flow.Kind)).
			Str("fromPrimary", gs.Primary.SystemID).Str("toPrimary", gs.Standby.SystemID).
			Str("fencedInstance", haFailoverOptions.Fenced.Instance).Msg("HA operation started")
		fmt.Fprintf(out, "Started failover %s on %s (%s): the primary %s is recorded as stopped (%s, %s), "+
			"and the standby %s is promoted (job %s).\n", flow.FlowID, gs.Name, gs.GroupID, gs.Primary.SystemID,
			haFailoverOptions.Fenced.Instance, haFailoverOptions.Fenced.Method, gs.Standby.SystemID, flow.Jobs[0].JobID)
		fmt.Fprintf(out, "Follow it with \"aiha-framework ha status %s\".\n", gs.Name)
		return nil
	},
}

var haResumeCmd = &cobra.Command{
	Use:   "resume <group>",
	Short: "Start an HA group's service again on its primary",
	Long: `Promote an HA group's primary again without switching roles, as after it
rebooted, or after its service stopped or a switch failed partway: it becomes
Primary if it is not, mounts the volume and starts the service.

It starts from "failover_pending" or "degraded", with the primary reporting its
disk up to date. The primary must itself see the standby connected and
Secondary. Otherwise, stop the standby's instance and record it with
--standby-stopped-instance and --stop-method: the standby is then fenced
until "ha rejoin". That is refused while the standby still contacts the
framework or the primary sees the link to it up.

The group is "switching" until the primary serves, then "degraded" until the
evaluator judges it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		flows, err := newFlowService(pool, nil)
		if err != nil {
			return err
		}
		var opts ha.ResumeOptions
		if cmd.Flags().Changed("standby-stopped-instance") || cmd.Flags().Changed("stop-method") {
			opts.StandbyStopped = &haResumeStopped
		}
		gs, flow, err := flows.Resume(ctx, args[0], "cli", haSwitchApproval, opts)
		if err != nil {
			return err
		}
		log.Info().Str("groupId", gs.GroupID).Str("flowId", flow.FlowID).Str("kind", string(flow.Kind)).
			Str("primary", gs.Primary.SystemID).Bool("standbyStopped", opts.StandbyStopped != nil).Msg("HA operation started")
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Started resume %s on %s (%s): the primary %s is promoted again (job %s)",
			flow.FlowID, gs.Name, gs.GroupID, gs.Primary.SystemID, flow.Jobs[0].JobID)
		if rec := opts.StandbyStopped; rec != nil {
			fmt.Fprintf(out, "; the standby %s is recorded as stopped (%s, %s)", gs.Standby.SystemID, rec.Instance, rec.Method)
		}
		fmt.Fprintln(out, ".")
		fmt.Fprintf(out, "Follow it with \"aiha-framework ha status %s\".\n", gs.Name)
		return nil
	},
}

var haRejoinCmd = &cobra.Command{
	Use:   "rejoin <group>",
	Short: "Bring an HA group's fenced standby back",
	Long: `Bring back the fenced standby of a degraded HA group, as after a failover or
a resume that recorded the standby stopped. Start its instance first, without
starting the service, and ask once its agent reports.

The primary waits for its peer, then the fenced node connects by an ordinary
connection and DRBD brings it up to date. Its fence is lifted once both nodes
report the pair in sync, and the group is "degraded" until the evaluator
judges it.

Nothing is discarded. If the fenced node wrote on its own since, DRBD drops
the connection at the handshake and the rejoin fails: at the primary's step
when the fenced node was already waiting for it, else at the fenced node's.
Then read both nodes' kernel logs ("journalctl -k -b") for a split-brain
reported while the failed rejoin ran, resolve it by hand, acknowledge the
error and ask again. It is refused while the fenced node reports itself
Primary, and stops if the primary stops being Primary.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		flows, err := newFlowService(pool, nil)
		if err != nil {
			return err
		}
		gs, flow, err := flows.Rejoin(ctx, args[0], "cli", haSwitchApproval)
		if err != nil {
			return err
		}
		log.Info().Str("groupId", gs.GroupID).Str("flowId", flow.FlowID).Str("kind", string(flow.Kind)).
			Str("primary", gs.Primary.SystemID).Str("fenced", gs.Standby.SystemID).Msg("HA operation started")
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Started rejoin %s on %s (%s): the primary %s waits for its peer (job %s), "+
			"then the fenced standby %s connects.\n", flow.FlowID, gs.Name, gs.GroupID, gs.Primary.SystemID,
			flow.Jobs[0].JobID, gs.Standby.SystemID)
		fmt.Fprintf(out, "Follow it with \"aiha-framework ha status %s\".\n", gs.Name)
		return nil
	},
}

// startHAFlow starts a setup or a teardown and says what happens next.
func startHAFlow(cmd *cobra.Command, group string, kind ha.FlowKind) error {
	ctx := cmd.Context()
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Only a setup seals a secret; a teardown needs no key.
	var flows *ha.FlowService
	if kind == ha.FlowSetup {
		box, err := loadSecretBox("the HA groups' shared secrets")
		if err != nil {
			return err
		}
		flows, err = newFlowService(pool, box)
		if err != nil {
			return err
		}
	} else if flows, err = newFlowService(pool, nil); err != nil {
		return err
	}

	var gs ha.GroupStatus
	var flow ha.Flow
	if kind == ha.FlowSetup {
		gs, flow, err = flows.Setup(ctx, group, "cli", haSetupOptions)
	} else {
		gs, flow, err = flows.Teardown(ctx, group, "cli")
	}
	if err != nil {
		return err
	}
	log.Info().Str("groupId", gs.GroupID).Str("flowId", flow.FlowID).Str("kind", string(flow.Kind)).
		Bool("overwriteDisk", kind == ha.FlowSetup && haSetupOptions.OverwriteDisk).Msg("HA operation started")
	out := cmd.OutOrStdout()
	first := "standby"
	if kind == ha.FlowTeardown {
		first = "primary"
	}
	fmt.Fprintf(out, "Started %s %s on %s (%s); the %s goes first (job %s).\n",
		flow.Kind, flow.FlowID, gs.Name, gs.GroupID, first, flow.Jobs[0].JobID)
	fmt.Fprintf(out, "Follow it with \"aiha-framework ha status %s\".\n", gs.Name)
	return nil
}

var haListCmd = &cobra.Command{
	Use:   "list",
	Short: "List HA groups",
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		svc, err := newHAService(pool, nil)
		if err != nil {
			return err
		}
		groups, err := svc.List(ctx)
		if err != nil {
			return err
		}
		if len(groups) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No HA groups")
			return nil
		}

		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "GROUP\tNAME\tSTATE\tVERDICT\tPRIMARY\tSTANDBY\tEVALUATED")
		for _, g := range groups {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				g.GroupID, g.Name, g.State, g.Verdict, g.Primary.SystemID, g.Standby.SystemID,
				ago(g.EvaluatedAt, g.Now))
		}
		return w.Flush()
	},
}

var haStatusCmd = &cobra.Command{
	Use:   "status <group>",
	Short: "Show an HA group's state, verdict and each node's latest report",
	Long: `Show an HA group by ID or name.

STATE governs what may be done next and changes only through a flow, an
operator, or a condition that has lasted. VERDICT is judged anew at every
evaluation, with its reasons. They are different on purpose: a broken
replication link is a verdict of error on a group whose state is degraded.

"Last sync observed" is when the earlier of the last two reports that showed
the link connected, both disks up to date and nothing out of sync arrived.
Data written after it is not known to be on the standby.

A fenced node shows the operation that recorded it stopped, with the instance
and how it was stopped. It stays fenced until a rejoin or a teardown
completes.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		svc, err := newHAService(pool, nil)
		if err != nil {
			return err
		}
		flows, err := newFlowService(pool, nil)
		if err != nil {
			return err
		}
		gs, err := svc.Get(ctx, args[0])
		if err != nil {
			return err
		}
		flow, err := flows.LatestFlow(ctx, gs.GroupID)
		if err != nil {
			return err
		}
		fences, err := flows.Fences(ctx, gs.GroupID)
		if err != nil {
			return err
		}
		printHAGroup(cmd.OutOrStdout(), gs, flow, fences, svc.Timings())
		return nil
	},
}

var haTransitionsCmd = &cobra.Command{
	Use:   "transitions <group>",
	Short: "List an HA group's switches, oldest first",
	Long: `List an HA group's switchovers, failovers, resumes and rejoins, oldest
first: who requested and approved each and why, the node recorded as stopped
with its instance and how it was stopped, whether the loss of writes was
accepted, the jobs of its steps, how it ended and how long it took.

Whoever approved a switch also confirmed the stop it records. "Last sync" is
the group's last sync observed when the switch was asked for: writes after it
were not known to be on the standby.

Setups and teardowns are not switches: "ha status" shows the latest of them.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		svc, err := newHAService(pool, nil)
		if err != nil {
			return err
		}
		flows, err := newFlowService(pool, nil)
		if err != nil {
			return err
		}
		gs, err := svc.Get(ctx, args[0])
		if err != nil {
			return err
		}
		records, err := flows.Transitions(ctx, gs.GroupID)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if len(records) == 0 {
			fmt.Fprintf(out, "No transitions for %s\n", gs.Name)
			return nil
		}
		for i, tr := range records {
			if i > 0 {
				fmt.Fprintln(out)
			}
			printHATransition(out, tr, gs.Now)
		}
		return nil
	},
}

var haEventsCmd = &cobra.Command{
	Use:   "events <group>",
	Short: "List an HA group's state and verdict changes, in sequence order",
	Long: `List an HA group's events in sequence order.

The sequence belongs to the group and has no gaps: to follow a group, pass the
last sequence number seen as --after.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		pool, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		svc, err := newHAService(pool, nil)
		if err != nil {
			return err
		}
		gs, events, err := svc.Events(ctx, args[0], haEventsAfter, haEventsLimit)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if len(events) == 0 {
			fmt.Fprintf(out, "No events for %s after %d\n", gs.Name, haEventsAfter)
			return nil
		}
		for _, e := range events {
			change := e.To
			if e.From != "" {
				change = e.From + " -> " + e.To
			}
			fmt.Fprintf(out, "%6d  %s  %-16s %s\n", e.Seq, e.At.Format(time.RFC3339), e.Kind, change)
			for _, r := range e.Reasons {
				fmt.Fprintf(out, "        %-9s %-7s %s\n", r.Severity, orDash(string(r.Node)), r.Message)
			}
		}
		return nil
	},
}

// printHAGroup writes a group for an operator, with its latest HA
// operation when it has had one and the records behind its fences.
func printHAGroup(out io.Writer, gs ha.GroupStatus, flow *ha.Flow, fences map[string]ha.FenceRecord, t ha.Timings) {
	fmt.Fprintf(out, "Group:      %s (%s)\n", gs.Name, gs.GroupID)
	fmt.Fprintf(out, "State:      %s\n", gs.State)
	fmt.Fprintf(out, "Verdict:    %s (evaluated %s)\n", gs.Verdict, ago(gs.EvaluatedAt, gs.Now))
	for _, r := range gs.Reasons {
		fmt.Fprintf(out, "            %-9s %-7s %s\n", r.Severity, orDash(string(r.Node)), r.Message)
	}

	fmt.Fprintf(out, "Last sync observed: %s\n", ago(gs.LastSyncConfirmedAt, gs.Now))

	r, s := gs.Resource, gs.Service
	fmt.Fprintf(out, "Resource:   %s on %s, mounted at %s, replication port %d\n", r.Name, r.Device, r.MountPoint, r.Port)
	service := fmt.Sprintf("%s, port %d", s.Unit, s.Port)
	if s.HealthPath != "" {
		service += ", health " + s.HealthPath
		if s.MaxHealthLatencyMs > 0 {
			service += fmt.Sprintf(" (limit %dms)", s.MaxHealthLatencyMs)
		}
	}
	if s.ExpectedGPUs > 0 {
		service += fmt.Sprintf(", %d GPU(s) expected", s.ExpectedGPUs)
	}
	fmt.Fprintf(out, "Service:    %s\n", service)
	if gs.ServiceAddress != "" {
		fmt.Fprintf(out, "Address:    %s\n", gs.ServiceAddress)
	}
	if flow != nil {
		printHAFlow(out, *flow)
		printRejoinHelp(out, gs, *flow)
	}

	for _, n := range []ha.Node{gs.Primary, gs.Standby} {
		fmt.Fprintln(out)
		var fence *ha.FenceRecord
		if fr, ok := fences[n.SystemID]; ok && n.Fenced {
			fence = &fr
		}
		printHANode(out, n, fence, gs.Now, t)
	}
}

// printHAFlow writes an HA operation and the jobs of its steps.
func printHAFlow(out io.Writer, f ha.Flow) {
	line := fmt.Sprintf("%s %s, %s at step %d", f.Kind, f.FlowID, f.Status, f.Step)
	if f.FinishedAt != nil {
		line += ", ended " + f.FinishedAt.Format(time.RFC3339)
	} else {
		line += ", started " + f.StartedAt.Format(time.RFC3339)
	}
	fmt.Fprintf(out, "Operation:  %s\n", line)
	if f.Message != "" {
		fmt.Fprintf(out, "            %s\n", f.Message)
	}
	for _, j := range f.Jobs {
		fmt.Fprintf(out, "            %s\n", describeFlowJob(j))
	}
}

// printRejoinHelp says how to go on after a rejoin whose step failed, while the
// standby is still fenced. A split-brain is the usual cause, and only the
// kernel lines logged while that rejoin ran are evidence of it: older ones from
// the same boot are not.
func printRejoinHelp(out io.Writer, gs ha.GroupStatus, f ha.Flow) {
	if f.Kind != ha.FlowRejoin || f.Status != ha.FlowFailed || f.FinishedAt == nil || !gs.Standby.Fenced ||
		!slices.ContainsFunc(f.Jobs, func(j ha.FlowJob) bool { return j.Status == job.StatusFailed }) {
		return
	}
	const journalTime = "2006-01-02 15:04:05 UTC"
	since := f.StartedAt.Truncate(time.Second)
	until := f.FinishedAt.Truncate(time.Second).Add(time.Second)
	lines := []string{
		"The fence stays. If a step did not connect, look for a split-brain in both nodes'",
		"kernel logs, logged while this rejoin ran:",
		fmt.Sprintf("  journalctl -k -b --since %q --until %q | grep -i split-brain",
			since.Format(journalTime), until.Format(journalTime)),
		"If one is there, resolve it by hand, then run",
		fmt.Sprintf("\"aiha-framework ha acknowledge %s\" and \"aiha-framework ha rejoin %s --approved-by <name>\".", gs.Name, gs.Name),
		"If none is, it is not a split-brain: find why the link did not come up, and discard nothing.",
	}
	for _, l := range lines {
		fmt.Fprintf(out, "            %s\n", l)
	}
}

// describeFlowJob renders a step's job as the queue has it.
func describeFlowJob(j ha.FlowJob) string {
	s := fmt.Sprintf("step %d  %s  job %s  %s", j.Step, j.SystemID, j.JobID, j.Status)
	if j.Message != "" {
		s += ": " + j.Message
	}
	return s
}

// printHATransition writes one switch of a group's history. now is the
// store's clock, for how long a running switch has taken so far.
func printHATransition(out io.Writer, tr ha.TransitionRecord, now time.Time) {
	f := tr.Flow
	field := func(label, value string) {
		fmt.Fprintf(out, "  %-11s %s\n", label+":", value)
	}

	fmt.Fprintf(out, "%s %s: %s\n", f.Kind, f.FlowID, describeOutcome(f, now))
	field("Requested", fmt.Sprintf("%s by %s", f.StartedAt.Format(time.RFC3339), orDash(f.RequestedBy)))
	field("Approved", "by "+orDash(tr.Approval.ApprovedBy))
	if tr.Approval.Reason != "" {
		field("Reason", tr.Approval.Reason)
	}
	if tr.Approval.IncidentID != "" {
		field("Incident", tr.Approval.IncidentID)
	}
	if tr.FromPrimary == tr.ToPrimary {
		field("Primary", tr.FromPrimary+", unchanged")
	} else {
		field("Primary", tr.FromPrimary+" -> "+tr.ToPrimary)
	}
	if tr.FencedSystemID != "" {
		stop := fmt.Sprintf("%s (%s, %s), confirmed by %s", tr.FencedSystemID, orDash(tr.FencedInstance),
			orDash(tr.FenceMethod), orDash(tr.Approval.ApprovedBy))
		if tr.FenceConfirmedAt != nil {
			stop += " at " + tr.FenceConfirmedAt.Format(time.RFC3339)
		}
		field("Stopped", stop)
	}
	if tr.FencedSystemID != "" || tr.DataLossAccepted {
		loss := "not accepted"
		if tr.DataLossAccepted {
			loss = "accepted"
		}
		field("Data loss", loss)
	}
	if s := tr.LastSyncConfirmedAt; s == nil {
		field("Last sync", "never observed before the request")
	} else {
		field("Last sync", fmt.Sprintf("%s (%s before the request)", s.Format(time.RFC3339),
			f.StartedAt.Sub(*s).Round(time.Second)))
	}
	if f.FinishedAt != nil {
		field("Ended", f.FinishedAt.Format(time.RFC3339))
	}
	if f.Message != "" {
		field("Message", f.Message)
	}
	for i, j := range f.Jobs {
		label := "Jobs:"
		if i > 0 {
			label = ""
		}
		fmt.Fprintf(out, "  %-11s %s\n", label, describeFlowJob(j))
	}
}

// describeOutcome renders how a flow ended and how long it took, or how far
// a running one has come.
func describeOutcome(f ha.Flow, now time.Time) string {
	const precision = 100 * time.Millisecond
	switch {
	case f.FinishedAt == nil:
		return fmt.Sprintf("%s at step %d, for %s so far", f.Status, f.Step, now.Sub(f.StartedAt).Round(precision))
	case f.Status == ha.FlowCompleted:
		return fmt.Sprintf("%s in %s", f.Status, f.FinishedAt.Sub(f.StartedAt).Round(precision))
	default:
		return fmt.Sprintf("%s at step %d after %s", f.Status, f.Step, f.FinishedAt.Sub(f.StartedAt).Round(precision))
	}
}

// describeFence renders what stands behind a node's fence.
func describeFence(fr ha.FenceRecord, now time.Time) string {
	s := "by " + fr.FlowID
	if fr.Kind != "" {
		s = fmt.Sprintf("by %s %s", fr.Kind, fr.FlowID)
	}
	if fr.Instance != "" || fr.Method != "" {
		s += fmt.Sprintf(" (%s, %s)", orDash(fr.Instance), orDash(fr.Method))
	}
	if fr.StartedAt != nil {
		s += " at " + ago(fr.StartedAt, now)
	}
	return s
}

// printHANode writes one node's latest report. fence is the record behind
// the node's fence, nil when it is not fenced or none is recorded.
func printHANode(out io.Writer, n ha.Node, fence *ha.FenceRecord, now time.Time, t ha.Timings) {
	title := fmt.Sprintf("%s  %s  %s", n.Role, n.SystemID, n.Address)
	if n.Fenced {
		title += "  FENCED"
	}
	fmt.Fprintln(out, strings.ToUpper(title[:1])+title[1:])
	if fence != nil {
		fmt.Fprintf(out, "  Fenced:       %s\n", describeFence(*fence, now))
	}
	if n.Disk != "" {
		fmt.Fprintf(out, "  Data disk:    %s (node %d)\n", n.Disk, n.NodeID)
	}
	if n.Report == nil {
		fmt.Fprintln(out, "  Reported:     never under this role")
		return
	}
	r := n.Report
	reported := ago(n.ReceivedAt, now)
	if n.ReceivedAt != nil && now.Sub(*n.ReceivedAt) > t.StaleAfter {
		reported += " — silent"
	}
	fmt.Fprintf(out, "  Reported:     %s (agent %s, host %s)\n", reported, orDash(n.AgentID), orDash(r.Hostname))
	fmt.Fprintf(out, "  Service:      %s\n", describeUnitCheck(r.Service))
	fmt.Fprintf(out, "  Port:         %s\n", describePortCheck(r.Port))
	fmt.Fprintf(out, "  Health API:   %s\n", describeHTTPCheck(r.HealthAPI))
	if r.PeerPort != nil || r.PeerHealthAPI != nil {
		fmt.Fprintf(out, "  Probe port:   %s\n", describePortCheck(r.PeerPort))
		fmt.Fprintf(out, "  Probe API:    %s\n", describeHTTPCheck(r.PeerHealthAPI))
	}
	if r.GPU != nil {
		if r.GPU.Error != "" {
			fmt.Fprintf(out, "  GPUs:         unreadable: %s\n", r.GPU.Error)
		} else {
			fmt.Fprintf(out, "  GPUs:         %d\n", r.GPU.Count)
		}
	}
	fmt.Fprintf(out, "  Replication:  %s\n", describeReplication(r.Replication))
}

func describeUnitCheck(u *model.HAUnitCheck) string {
	switch {
	case u == nil:
		return "not measured"
	case u.Error != "":
		return "unreadable: " + u.Error
	case u.LoadState == "not-found":
		return "unit not found"
	default:
		return orDash(u.ActiveState) + "/" + orDash(u.SubState)
	}
}

func describePortCheck(p *model.HAPortCheck) string {
	switch {
	case p == nil:
		return "not measured"
	case p.Open:
		return "open (" + p.Address + ")"
	case p.Error != "":
		return "closed (" + p.Address + "): " + p.Error
	default:
		return "closed (" + p.Address + ")"
	}
}

func describeHTTPCheck(c *model.HAHTTPCheck) string {
	switch {
	case c == nil:
		return "not measured"
	case c.StatusCode == 0:
		return fmt.Sprintf("no answer after %dms: %s", c.LatencyMs, orDash(c.Error))
	default:
		return fmt.Sprintf("%d in %dms (%s)", c.StatusCode, c.LatencyMs, c.URL)
	}
}

func describeReplication(r *model.HAReplicationStatus) string {
	switch {
	case r == nil:
		return "not reported"
	case r.Error != "":
		return "unreadable: " + r.Error
	case r.ResourceAbsent:
		return "resource not up on this node"
	}
	link := orDash(r.Connection)
	if r.Sync != "" {
		link += "/" + r.Sync
	}
	s := fmt.Sprintf("%s/%s, %s, disk %s/%s", orDash(r.Role), orDash(r.PeerRole), link, orDash(r.Disk), orDash(r.PeerDisk))
	if r.OutOfSyncBytes != nil {
		s += ", " + describeBytes(r.OutOfSyncBytes) + " out of sync"
	} else {
		s += ", out-of-sync amount unknown"
	}
	return s
}

// ago renders a moment as its age against now, or "never".
func ago(t *time.Time, now time.Time) string {
	if t == nil {
		return "never"
	}
	return fmt.Sprintf("%s (%s ago)", t.Format(time.RFC3339), now.Sub(*t).Round(time.Second))
}

func init() {
	f := haCreateCmd.Flags()
	f.StringVar(&haCreateSpec.Name, "name", "", "group name: lowercase letters, digits and hyphens (required)")
	f.StringVar(&haCreateSpec.Primary.SystemID, "primary", "", "system ID of the primary (required)")
	f.StringVar(&haCreateSpec.Primary.Address, "primary-address", "", "private IP address of the primary (required)")
	f.StringVar(&haCreateSpec.Standby.SystemID, "standby", "", "system ID of the standby (required)")
	f.StringVar(&haCreateSpec.Standby.Address, "standby-address", "", "private IP address of the standby (required)")
	f.StringVar(&haCreateSpec.Primary.Disk, "primary-disk", "", "the primary's data disk, a /dev/disk/by-id path from its inventory")
	f.StringVar(&haCreateSpec.Standby.Disk, "standby-disk", "", "the standby's data disk, a /dev/disk/by-id path from its inventory")
	f.StringVar(&haCreateSpec.Resource.Name, "resource", "", "replication resource configured by hand to adopt, instead of the disks")
	f.StringVar(&haCreateSpec.Resource.Device, "device", "/dev/drbd0", "replicated device the filesystem sits on")
	f.StringVar(&haCreateSpec.Resource.MountPoint, "mount-point", "/data", "where the primary mounts the replicated volume")
	f.IntVar(&haCreateSpec.Resource.Port, "replication-port", 7789, "replication TCP port on both nodes")
	f.StringVar(&haCreateSpec.Service.Unit, "service-unit", "", "systemd unit of the protected service (required)")
	f.IntVar(&haCreateSpec.Service.Port, "service-port", 0, "TCP port the service listens on (required)")
	f.StringVar(&haCreateSpec.Service.HealthPath, "health-path", "", "HTTP path of the service's health API; empty skips the check")
	f.DurationVar(&haCreateMaxLatency, "max-health-latency", 0,
		fmt.Sprintf("health API latency above which the group needs attention, below %s; 0 skips the check",
			model.HAHealthAPITimeout))
	f.IntVar(&haCreateSpec.Service.ExpectedGPUs, "expected-gpus", 0, "GPUs each node must see; 0 skips the check")
	f.StringVar(&haCreateSpec.ServiceAddress, "service-address", "", "where clients reach the service, recorded for switches")
	for _, name := range []string{"name", "primary", "primary-address", "standby", "standby-address", "service-unit", "service-port"} {
		_ = haCreateCmd.MarkFlagRequired(name)
	}

	haEventsCmd.Flags().Int64Var(&haEventsAfter, "after", 0, "list events after this sequence number")
	haEventsCmd.Flags().IntVar(&haEventsLimit, "limit", 50, "how many events to list, at most 1000")

	haSetupCmd.Flags().BoolVar(&haSetupOptions.OverwriteDisk, "overwrite-disk", false,
		"write over a data disk that has no signature but holds data, instead of refusing it")

	f = haSwitchoverCmd.Flags()
	f.StringVar(&haSwitchApproval.ApprovedBy, "approved-by", "", "who approved the switch (required)")
	f.StringVar(&haSwitchApproval.Reason, "reason", "", "why the switch is made")
	f.StringVar(&haSwitchApproval.IncidentID, "incident", "", "the incident or change the switch answers")
	_ = haSwitchoverCmd.MarkFlagRequired("approved-by")

	f = haFailoverCmd.Flags()
	f.StringVar(&haSwitchApproval.ApprovedBy, "approved-by", "", "who approved the failover and confirmed the primary stopped (required)")
	f.StringVar(&haSwitchApproval.Reason, "reason", "", "why the failover is made")
	f.StringVar(&haSwitchApproval.IncidentID, "incident", "", "the incident the failover answers")
	f.StringVar(&haFailoverOptions.Fenced.Instance, "fenced-instance", "", "the primary's instance you stopped (required)")
	f.StringVar(&haFailoverOptions.Fenced.Method, "fence-method", "", "how you stopped it: stop or terminate (required)")
	f.BoolVar(&haFailoverOptions.AcceptDataLoss, "accept-data-loss", false,
		"accept the loss of writes after the last sync observed (required)")
	for _, name := range []string{"approved-by", "fenced-instance", "fence-method", "accept-data-loss"} {
		_ = haFailoverCmd.MarkFlagRequired(name)
	}

	f = haResumeCmd.Flags()
	f.StringVar(&haSwitchApproval.ApprovedBy, "approved-by", "", "who approved the resume (required)")
	f.StringVar(&haSwitchApproval.Reason, "reason", "", "why the service is started again")
	f.StringVar(&haSwitchApproval.IncidentID, "incident", "", "the incident the resume answers")
	f.StringVar(&haResumeStopped.Instance, "standby-stopped-instance", "",
		"the standby's instance you stopped, when the primary does not see the standby connected")
	f.StringVar(&haResumeStopped.Method, "stop-method", "", "how you stopped it: stop or terminate")
	_ = haResumeCmd.MarkFlagRequired("approved-by")
	haResumeCmd.MarkFlagsRequiredTogether("standby-stopped-instance", "stop-method")

	f = haRejoinCmd.Flags()
	f.StringVar(&haSwitchApproval.ApprovedBy, "approved-by", "", "who approved the rejoin (required)")
	f.StringVar(&haSwitchApproval.Reason, "reason", "", "why the node rejoins, such as how a split-brain was resolved")
	f.StringVar(&haSwitchApproval.IncidentID, "incident", "", "the incident the rejoin answers")
	_ = haRejoinCmd.MarkFlagRequired("approved-by")

	haCmd.AddCommand(haCreateCmd, haListCmd, haStatusCmd, haEventsCmd, haSetupCmd, haTeardownCmd, haAcknowledgeCmd,
		haSwitchoverCmd, haFailoverCmd, haResumeCmd, haRejoinCmd, haTransitionsCmd)
	rootCmd.AddCommand(haCmd)
}
