package ext

import (
	"regexp"
	"strings"
)

var announces = regexp.MustCompile(`(?i)^(?:(?:ok(?:ay)?|now|next|then|so|first|also|and|but)[,:]?\s+)*(?:let me|let['’]s|i['’]ll|i will|i['’]m going to|i am going to|i need to|i should)\b`)

// UnfinishedHint is what to tell a model whose final text reads like the
// middle of its work, empty when it does not. For Config.ProseCheck.
//
// It looks at the last sentence only: whether that announces a next step
// ("Let's implement.") or leaves off at a colon. An answer that mentions
// plans earlier, or offers something to the user, is left alone. English
// only; in another language it stays silent, which is what there was before.
func UnfinishedHint(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	last := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(lines[len(lines)-1]), "-*•> "))
	if last == "" {
		return ""
	}
	sentence := last
	if i := strings.LastIndexAny(strings.TrimRight(last, ".!…: "), ".!?"); i >= 0 && i+1 < len(last) && last[i+1] == ' ' {
		sentence = strings.TrimSpace(last[i+1:])
	}
	offers := strings.Contains(strings.ToLower(sentence), "let me know")
	if offers || !strings.HasSuffix(last, ":") && !announces.MatchString(sentence) {
		return ""
	}
	return "It reads as if you were about to go on. If there is work left, do it now with the next script. If everything is done, give the result with answer(result)."
}
