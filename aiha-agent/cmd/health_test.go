//go:build !rescue

package cmd

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

// scriptedHealth answers each report with the next scripted response, and
// signals every call so that a test can wait for one without sleeping.
type scriptedHealth struct {
	mu     sync.Mutex
	answer func(n int) (model.AgentHealthResp, error)
	sent   []model.AgentHealthReq
	calls  chan int
}

func newScriptedHealth(answer func(n int) (model.AgentHealthResp, error)) *scriptedHealth {
	return &scriptedHealth{answer: answer, calls: make(chan int, 100)}
}

func (s *scriptedHealth) Health(_ context.Context, _ string, req model.AgentHealthReq) (model.AgentHealthResp, error) {
	s.mu.Lock()
	s.sent = append(s.sent, req)
	n := len(s.sent)
	s.mu.Unlock()
	s.calls <- n
	return s.answer(n)
}

func (s *scriptedHealth) reports() []model.AgentHealthReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.AgentHealthReq(nil), s.sent...)
}

// measureEcho reports which assignment it was asked to measure under.
func measureEcho(_ context.Context, a *model.HAAssignment) model.AgentHealthReq {
	req := model.AgentHealthReq{CollectedAt: time.Now()}
	if a != nil {
		req.GroupID, req.Role = a.GroupID, a.Role
	}
	return req
}

func assigned(groupID string) model.AgentHealthResp {
	return model.AgentHealthResp{
		Assigned: true, ReportIntervalSeconds: 30,
		Assignment: &model.HAAssignment{GroupID: groupID, Role: "primary",
			Service: model.HAServiceSpec{Unit: "ai.service", Port: 8000}},
	}
}

// waitCalls waits for the n-th call, failing after timeout.
func waitCalls(t *testing.T, s *scriptedHealth, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case got := <-s.calls:
			if got >= n {
				return
			}
		case <-deadline:
			t.Fatalf("waited %s for call %d; reports: %+v", timeout, n, s.reports())
		}
	}
}

// runHealthLoop runs the loop against s until the test ends. results may be
// nil.
func runHealthLoop(t *testing.T, s *scriptedHealth, results <-chan struct{}) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reportHealth(ctx, s, measureEcho, "token", results)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return cancel
}

func TestReportHealthMeasuresAtOnceUnderANewAssignment(t *testing.T) {
	s := newScriptedHealth(func(int) (model.AgentHealthResp, error) { return assigned("g1"), nil })
	runHealthLoop(t, s, nil)

	// The first report has nothing to measure; the second follows at once,
	// under the assignment the first answer carried.
	waitCalls(t, s, 2, 2*time.Second)
	got := s.reports()
	if got[0].GroupID != "" || got[1].GroupID != "g1" || got[1].Role != "primary" {
		t.Fatalf("reports = %+v", got)
	}
}

func TestReportHealthDoesNotSpinOnChangingAnswers(t *testing.T) {
	s := newScriptedHealth(func(n int) (model.AgentHealthResp, error) {
		return assigned(string(rune('a' + n))), nil
	})
	runHealthLoop(t, s, nil)

	waitCalls(t, s, 2, 2*time.Second)
	// One immediate report per change, then the interval: the third report
	// must not follow at once even though the answer changed again.
	select {
	case n := <-s.calls:
		t.Fatalf("report %d sent without waiting the interval", n)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestReportHealthRetriesAFailedReport(t *testing.T) {
	s := newScriptedHealth(func(n int) (model.AgentHealthResp, error) {
		if n == 1 {
			return model.AgentHealthResp{}, errors.New("framework unavailable")
		}
		return model.AgentHealthResp{ReportIntervalSeconds: 30}, nil
	})
	runHealthLoop(t, s, nil)

	// Retried after the first backoff, well before the normal interval.
	waitCalls(t, s, 2, 3*time.Second)
}

// Each report carries the token of the answer before it, and a failed report
// leaves the token as it was.
func TestReportHealthCarriesTheLastObserveToken(t *testing.T) {
	t1 := time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC)
	s := newScriptedHealth(func(n int) (model.AgentHealthResp, error) {
		switch n {
		case 2:
			// A new assignment, so that the next report follows at once.
			resp := assigned("g1")
			resp.ObserveToken = &t1
			return resp, nil
		case 4:
			return assigned("g1"), nil
		}
		return model.AgentHealthResp{}, errors.New("framework unavailable")
	})
	runHealthLoop(t, s, nil)

	// 1 fails and 2 follows after a backoff; 3 follows 2 at once, fails, and
	// 4 follows after another backoff.
	waitCalls(t, s, 4, 5*time.Second)
	got := s.reports()
	want := []*time.Time{nil, nil, &t1, &t1}
	for i, w := range want {
		switch g := got[i].ObservedAfter; {
		case w == nil && g != nil:
			t.Errorf("report %d carried token %s, want none", i+1, g)
		case w != nil && (g == nil || !g.Equal(*w)):
			t.Errorf("report %d carried token %v, want %s", i+1, g, w)
		}
	}
}

// tokenedAnswers answers every report with the same assignment and a token of
// its own, the n-th one at base plus n seconds.
func tokenedAnswers(base time.Time) func(n int) (model.AgentHealthResp, error) {
	return func(n int) (model.AgentHealthResp, error) {
		resp := assigned("g1")
		token := base.Add(time.Duration(n) * time.Second)
		resp.ObserveToken = &token
		return resp, nil
	}
}

// quiet fails the test if another report follows within a while: the loop is
// back to waiting the interval.
func quiet(t *testing.T, s *scriptedHealth) {
	t.Helper()
	select {
	case n := <-s.calls:
		t.Fatalf("report %d sent without waiting the interval; reports: %+v", n, s.reports())
	case <-time.After(300 * time.Millisecond):
	}
}

// A job's result brings two reports at once. The second carries the token
// of the first's answer, given after the result, so it can confirm the step.
func TestReportHealthReportsTwiceAtOnceAfterAJobResult(t *testing.T) {
	base := time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC)
	s := newScriptedHealth(tokenedAnswers(base))
	results := make(chan struct{}, 1)
	runHealthLoop(t, s, results)

	// The first report and the one under the new assignment, then the
	// interval.
	waitCalls(t, s, 2, 2*time.Second)
	quiet(t, s)

	results <- struct{}{}
	waitCalls(t, s, 4, 2*time.Second)
	got := s.reports()
	if g := got[3].ObservedAfter; g == nil || !g.Equal(base.Add(3*time.Second)) {
		t.Errorf("the second report after the result carried token %v, want the first one's answer's", g)
	}
	quiet(t, s)
}

// A result that arrives while a report is on its way still brings two after
// it: the report under way was measured, and answered, before the job ended
// for all the loop knows.
func TestReportHealthReportsTwiceAfterAResultDuringAReport(t *testing.T) {
	base := time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC)
	results := make(chan struct{}, 1)
	answer := tokenedAnswers(base)
	s := newScriptedHealth(func(n int) (model.AgentHealthResp, error) {
		if n == 2 {
			results <- struct{}{}
		}
		return answer(n)
	})
	runHealthLoop(t, s, results)

	waitCalls(t, s, 4, 2*time.Second)
	got := s.reports()
	if g := got[3].ObservedAfter; g == nil || !g.Equal(base.Add(3*time.Second)) {
		t.Errorf("report 4 carried token %v, want the answer to report 3, sent after the result", g)
	}
	quiet(t, s)
}

func TestHealthInterval(t *testing.T) {
	for _, tc := range []struct {
		seconds int
		want    time.Duration
	}{
		{0, minHealthInterval},
		{-5, minHealthInterval},
		{30, 30 * time.Second},
		{86400, maxHealthInterval},
	} {
		if got := healthInterval(tc.seconds); got != tc.want {
			t.Errorf("healthInterval(%d) = %s, want %s", tc.seconds, got, tc.want)
		}
	}
}
