package diag

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The model's summary is an explanation for the operator, shown as written.
// What the agent recommends is the action code, which is validated; the
// summary is only looked over for what the prompt asks it to leave out, and
// what is found is shown as a warning beside it, never a reason to reject the
// answer.

// serviceChanges are the actions that change the service, each with the words
// that name it in a summary. Observing and investigating are not looked for:
// suggesting them out of scope does no harm.
var serviceChanges = []struct {
	action Action
	words  []string
}{
	{ActionFailover, []string{"전환", "절체", "페일오버", "failover", "switchover"}},
	{ActionRestartService, []string{"재시작", "재기동", "restart"}},
	{ActionRestoreFromBackup, []string{"복원", "restore"}},
}

// recommending are the endings and words that make a Korean sentence ask the
// reader to do something.
var recommending = []string{"세요", "십시오", "바랍니다", "권장", "권고", "해야", "하라"}

// checkSummary returns a warning for each thing the summary has that the
// prompt asks it to leave out: Chinese or Japanese characters, and a sentence
// recommending a service change that is not among the fault type's actions.
// The second is told by words alone, so a sentence that recommends against
// the change is flagged too.
func checkSummary(summary string, actions []Action) []string {
	var warnings []string
	if runs := hanAndKana(summary); len(runs) > 0 {
		warnings = append(warnings, "한자·가나 섞임: "+strings.Join(runs, ", "))
	}
	for _, s := range sentences(summary) {
		lower := strings.ToLower(s)
		if !containsAny(lower, recommending) {
			continue
		}
		for _, sc := range serviceChanges {
			if !slices.Contains(actions, sc.action) && containsAny(lower, sc.words) {
				warnings = append(warnings, fmt.Sprintf("범위 밖 조치(%s)를 권하는 문장: %q", sc.action, s))
			}
		}
	}
	return warnings
}

// hanAndKana returns the runs of Chinese characters and Japanese kana in a
// text, each once, in the order they appear.
func hanAndKana(text string) []string {
	var runs []string
	var run strings.Builder
	flush := func() {
		if run.Len() > 0 {
			runs = appendNew(runs, run.String())
			run.Reset()
		}
	}
	for _, r := range text {
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana) {
			run.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return runs
}

// sentences splits a text after each full stop followed by a space or the
// end, question or exclamation mark, ideographic full stop and line break.
func sentences(text string) []string {
	var out []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	start := 0
	for i, r := range text {
		end := i + utf8.RuneLen(r)
		switch r {
		case '.':
			if end < len(text) && text[end] != ' ' && text[end] != '\n' {
				continue
			}
		case '?', '!', '。', '\n':
		default:
			continue
		}
		add(text[start:end])
		start = end
	}
	add(text[start:])
	return out
}

func containsAny(s string, words []string) bool {
	return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(s, w) })
}
