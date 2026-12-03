//go:build !rescue

package cmd

import (
	"context"
	"reflect"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/rs/zerolog/log"
)

// Bounds on the report interval the framework asks for. The floor keeps a
// misconfigured framework from turning the checks into a loop; the ceiling
// keeps a node from going quiet for so long that it reads as dead.
const (
	minHealthInterval = 10 * time.Second
	maxHealthInterval = 10 * time.Minute
)

// healthReporter is the part of the framework client this loop uses.
type healthReporter interface {
	Health(ctx context.Context, agentToken string, req model.AgentHealthReq) (model.AgentHealthResp, error)
}

// healthMeasurer takes the measurements an assignment asks for. It is a
// parameter so that the loop can be exercised without a service to check.
type healthMeasurer func(ctx context.Context, a *model.HAAssignment) model.AgentHealthReq

// reportHealth reports this node's health for as long as ctx lasts, and keeps
// the HA assignment each answer carries.
//
// It runs beside the job loop, never inside it. The framework judges a node
// silent from these reports alone, and a backup can hold the job loop for
// hours; a primary busy with a backup must not look like one that has died.
//
// It never stops the agent. A system in no HA group reports so that it notices
// when it joins one; it costs one indexed lookup per interval.
//
// Each report carries the observation token of the last answer received before
// its measurements began. Answers arrive only between reports, so the token
// held when measuring starts is that one; a failed report keeps it, since no
// newer answer exists.
//
// A signal on results, sent once the framework has accepted a job's result,
// brings two reports at once instead of waiting the interval. The first
// still carries a token from before the result; its answer's token is after
// it, so the second is measured after the job ended and can confirm its step.
// A nil results never signals.
func reportHealth(ctx context.Context, client healthReporter, measure healthMeasurer, agentToken string, results <-chan struct{}) {
	var (
		assignment *model.HAAssignment
		token      *time.Time
	)
	delay := backoffBase
	// remeasured is set after an immediate report under a new assignment, so
	// that a framework whose answers keep changing cannot drive a loop.
	remeasured := false
	// owed counts the reports still to send at once after a job's result.
	owed := 0

	for {
		req := measure(ctx, assignment)
		req.ObservedAfter = token
		resp, err := client.Health(ctx, agentToken, req)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn().Err(err).Dur("retryIn", delay).Msg("Could not report this node's health")
			if !sleepOrDone(ctx, jitter(delay)) {
				return
			}
			delay = min(2*delay, maxHealthInterval)
			continue
		}
		delay = backoffBase
		token = resp.ObserveToken

		next := resp.Assignment
		if !resp.Assigned {
			next = nil
		}
		changed := !reflect.DeepEqual(assignment, next)
		if changed {
			logAssignment(assignment, next)
		}
		assignment = next

		// Measured at once under a new assignment: the report just sent was
		// taken under the old one, and the framework does not judge it.
		if changed && next != nil && !remeasured {
			remeasured = true
			continue
		}
		remeasured = false

		if owed > 0 {
			owed--
			continue
		}
		result, ok := waitToReport(ctx, healthInterval(resp.ReportIntervalSeconds), results)
		if !ok {
			return
		}
		if result {
			// This report is the first of the two; one more is owed.
			owed = 1
		}
	}
}

// waitToReport waits for d or for a job's result, whichever comes first, and
// says whether it was the result. ok is false once ctx has ended.
func waitToReport(ctx context.Context, d time.Duration, results <-chan struct{}) (result, ok bool) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, false
	case <-timer.C:
		return false, true
	case <-results:
		return true, true
	}
}

// healthInterval bounds the interval the framework asked for.
func healthInterval(seconds int) time.Duration {
	return min(max(time.Duration(seconds)*time.Second, minHealthInterval), maxHealthInterval)
}

// logAssignment records a change of HA assignment. It is rare and worth
// seeing in the agent's own log.
func logAssignment(prev, next *model.HAAssignment) {
	if next == nil {
		log.Info().Str("groupId", prev.GroupID).Msg("This node no longer belongs to an HA group")
		return
	}
	log.Info().Str("groupId", next.GroupID).Str("role", next.Role).
		Str("unit", next.Service.Unit).Str("resource", next.Resource.Name).
		Msg("HA assignment received")
}
