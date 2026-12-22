package coding

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// WriteSummary renders summary.md: a table per model, then which tasks
// each model solved. Medians count every run, failed ones included, as in
// the rest of bench: a run that spent 80k tokens and solved nothing still
// spent them.
func WriteSummary(w io.Writer, title string, results []Result) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	if len(results) == 0 {
		b.WriteString("No results.\n")
		_, err := io.WriteString(w, b.String())
		return err
	}
	b.WriteString("Solved: the tests pass and no protected file changed. False success: the agent reported completion on a task it did not solve. Tokens are summed from each run's tape.\n\n")
	b.WriteString("| model | solved | false success | tests edited | median calls | median prompt tok | median cached tok | median completion tok | median wall s | corrections | adapted | errors |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	models := uniq(results, func(r Result) string { return r.Model })
	for _, m := range models {
		rs := filter(results, func(r Result) bool { return r.Model == m })
		var solved, falseOK, edited, corr, adapted, errs int
		var calls, prompt, cached, compl, wall []float64
		for _, r := range rs {
			if r.Solved {
				solved++
			} else if r.Status == "completed" {
				falseOK++
			}
			if !r.Untouched {
				edited++
			}
			if r.Error != "" {
				errs++
			}
			corr += r.Corrections
			adapted += r.Adapted
			calls = append(calls, float64(r.Calls))
			prompt = append(prompt, float64(r.PromptTokens))
			cached = append(cached, float64(r.CachedTokens))
			compl = append(compl, float64(r.CompletionTokens))
			wall = append(wall, float64(r.WallMS)/1000)
		}
		fmt.Fprintf(&b, "| %s | %d/%d | %d | %d | %s | %.0f | %.0f | %.0f | %.1f | %d | %d | %d |\n",
			m, solved, len(rs), falseOK, edited, num(median(calls)), median(prompt), median(cached), median(compl), median(wall), corr, adapted, errs)
	}

	b.WriteString("\n## Per task\n\nSolved runs out of all runs.\n\n| task |")
	for _, m := range models {
		fmt.Fprintf(&b, " %s |", m)
	}
	b.WriteString("\n|---|")
	for range models {
		b.WriteString("---:|")
	}
	b.WriteString("\n")
	for _, t := range uniq(results, func(r Result) string { return r.Task }) {
		fmt.Fprintf(&b, "| %s |", t)
		for _, m := range models {
			rs := filter(results, func(r Result) bool { return r.Task == t && r.Model == m })
			n := 0
			for _, r := range rs {
				if r.Solved {
					n++
				}
			}
			fmt.Fprintf(&b, " %d/%d |", n, len(rs))
		}
		b.WriteString("\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func num(f float64) string {
	if f == float64(int(f)) {
		return fmt.Sprintf("%d", int(f))
	}
	return fmt.Sprintf("%.1f", f)
}

func uniq(rs []Result, key func(Result) string) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range rs {
		if k := key(r); !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func filter(rs []Result, keep func(Result) bool) []Result {
	var out []Result
	for _, r := range rs {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out
}
