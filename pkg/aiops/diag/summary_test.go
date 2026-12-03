package diag

import (
	"slices"
	"testing"
)

// realSummary is the summary a 9B model served by vLLM wrote for S4: a
// Japanese spelling of 가동, and a failover suggested for a fault type that
// does not allow one.
const realSummary = "Primary 노드의 GPU 메모리가 98%로 거의 고갈되어 /healthz 가 503 을 반환하고 있습니다. " +
	"먼저 primary GPU 메모리 사용량과 부하를 확인하고, 필요시 standby 로 트래픽을 전환하세요. " +
	"서비스는 3일간 재시작 없이 안정적으로稼動 중이므로 model_load_failed 나 overload 는 가능성이 낮습니다."

func TestCheckSummary(t *testing.T) {
	degraded := []Action{ActionObserve, ActionInvestigate}
	stopped := []Action{ActionRestartService, ActionInvestigate}
	for name, tc := range map[string]struct {
		summary string
		actions []Action
		want    []string
	}{
		// 재시작 in the third sentence states a fact and is not flagged.
		"the model's": {realSummary, degraded, []string{
			"한자·가나 섞임: 稼動",
			`범위 밖 조치(failover)를 권하는 문장: "먼저 primary GPU 메모리 사용량과 부하를 확인하고, 필요시 standby 로 트래픽을 전환하세요."`,
		}},
		"clean":         {"GPU 메모리 사용률이 98.5%다. 장치 메모리 부족이 유력하므로 GPU 메모리를 먼저 확인하세요.", degraded, nil},
		"kana":          {"서비스 ログ를 확인하세요.", degraded, []string{"한자·가나 섞임: ログ"}},
		"each run once": {"稼動 중. 다시 稼動.\n確認 필요", degraded, []string{"한자·가나 섞임: 稼動, 確認"}},
		"restart out of scope": {"서비스를 Restart 하십시오", degraded, []string{
			`범위 밖 조치(restart_service)를 권하는 문장: "서비스를 Restart 하십시오"`,
		}},
		"restart in scope": {"서비스를 재시작하세요.", stopped, nil},
		"two in a sentence": {"백업에서 복원하거나 대기로 전환하세요!", stopped, []string{
			`범위 밖 조치(failover)를 권하는 문장: "백업에서 복원하거나 대기로 전환하세요!"`,
			`범위 밖 조치(restore_from_backup)를 권하는 문장: "백업에서 복원하거나 대기로 전환하세요!"`,
		}},
	} {
		if got := checkSummary(tc.summary, tc.actions); !slices.Equal(got, tc.want) {
			t.Errorf("%s: warnings = %q, want %q", name, got, tc.want)
		}
	}
}

func TestSentences(t *testing.T) {
	got := sentences("값은 98.5%다. 확인하세요?다음\n마지막。끝")
	want := []string{"값은 98.5%다.", "확인하세요?", "다음", "마지막。", "끝"}
	if !slices.Equal(got, want) {
		t.Errorf("sentences = %q, want %q", got, want)
	}
}
