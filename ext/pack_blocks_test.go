package ext_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

func blocksSandbox(t *testing.T) (*sandbox.Sandbox, *[]sandbox.Event) {
	t.Helper()
	s := sandbox.New(ext.BlocksPack(ext.BlocksOptions{}))
	var blocks []sandbox.Event
	s.SetOnEvent(func(e sandbox.Event) {
		if e.Kind == sandbox.EventBlock {
			blocks = append(blocks, e)
		}
	})
	return s, &blocks
}

// The payload is the renderer's contract, so the test pins it as JSON —
// the shape a client actually receives — rather than as Go values.
func payloadJSON(t *testing.T, e sandbox.Event) string {
	t.Helper()
	b, err := json.Marshal(e.Payload)
	if err != nil {
		t.Fatalf("payload does not marshal: %v", err)
	}
	return string(b)
}

func TestBlocksEmitTheContractShapes(t *testing.T) {
	s, blocks := blocksSandbox(t)
	_, _, err := s.ExecuteTurn(`
var rows = [{region: "North", revenue: 1972.6}, {region: "West", revenue: 2285.25}];
emitMarkdown("**Revenue** by region");
emitTable({title: "Regions", columns: ["region", "revenue"], rows: rows});
emitChart({variant: "bar", data: rows, x: "region", series: ["revenue"]});
emitStats({items: [{label: "Total", value: "4,257.85", unit: "EUR", delta: 0.12}]});
`, nil)
	if err != nil {
		t.Fatalf("script: %v", err)
	}
	want := []struct{ summary, payload string }{
		{"markdown", `{"markdown":"**Revenue** by region"}`},
		{"table", `{"columns":["region","revenue"],"rows":[{"region":"North","revenue":1972.6},{"region":"West","revenue":2285.25}],"title":"Regions"}`},
		{"chart", `{"data":[{"region":"North","revenue":1972.6},{"region":"West","revenue":2285.25}],"series":["revenue"],"variant":"bar","x":"region"}`},
		{"stats", `{"items":[{"delta":0.12,"label":"Total","unit":"EUR","value":"4,257.85"}]}`},
	}
	if len(*blocks) != len(want) {
		t.Fatalf("got %d blocks, want %d", len(*blocks), len(want))
	}
	for i, w := range want {
		e := (*blocks)[i]
		if e.Summary != w.summary || payloadJSON(t, e) != w.payload {
			t.Errorf("block %d = %s %s\nwant      %s %s", i, e.Summary, payloadJSON(t, e), w.summary, w.payload)
		}
	}
	if _, ok := s.TakeAnswer(); ok {
		t.Error("emitting a block ended the run")
	}
}

// A renderer reading value as a string shows nothing for a number, so the
// pack converts rather than letting the figure vanish.
func TestBlocksStatsConvertsNumericValues(t *testing.T) {
	s, blocks := blocksSandbox(t)
	if _, _, err := s.ExecuteTurn(`emitStats({items: [{label: "Orders", value: 7}, {label: "Revenue", value: 6137.85}]})`, nil); err != nil {
		t.Fatalf("script: %v", err)
	}
	got := payloadJSON(t, (*blocks)[0])
	if !strings.Contains(got, `"value":"7"`) || !strings.Contains(got, `"value":"6137.85"`) {
		t.Errorf("numeric values not converted to strings: %s", got)
	}
}

// Each case is a spec a renderer would draw wrong without saying so.
func TestBlocksRejectSpecsThatWouldDrawWrong(t *testing.T) {
	rows := `[{region: "North", revenue: 1}]`
	cases := []struct{ name, script, want string }{
		{"chart series not in rows", `emitChart({variant: "bar", data: ` + rows + `, x: "region", series: ["total"]})`, `series "total" is a key of no row`},
		{"chart x not in rows", `emitChart({variant: "bar", data: ` + rows + `, x: "month", series: ["revenue"]})`, `x "month" is a key of no row`},
		{"chart unit not a string", `emitChart({variant: "bar", data: ` + rows + `, x: "region", series: ["revenue"], unit: 5})`, "unit must be a short string"},
		{"chart unit too long", `emitChart({variant: "bar", data: ` + rows + `, x: "region", series: ["revenue"], unit: "million euros"})`, "put the explanation in the title"},
		{"chart horizontal not a boolean", `emitChart({variant: "bar", data: ` + rows + `, x: "region", series: ["revenue"], horizontal: "yes"})`, "horizontal must be true or false"},
		{"chart horizontal on a line", `emitChart({variant: "line", data: ` + rows + `, x: "region", series: ["revenue"], horizontal: true})`, "horizontal only applies to bar charts, not line"},
		{"chart without data", `emitChart({variant: "bar", data: [], x: "region", series: ["revenue"]})`, "data must be a non-empty array"},
		{"table column not in rows", `emitTable({columns: ["region", "Revenue"], rows: ` + rows + `})`, `column "Revenue" is a key of no row, so it would show empty; the rows have "region", "revenue"`},
		{"table without columns", `emitTable({rows: ` + rows + `})`, "columns must be a non-empty array"},
		{"stats without label", `emitStats({items: [{value: "1"}]})`, "items[0] has no label"},
		{"stats NaN", `emitStats({items: [{label: "Avg", value: 0/0}]})`, "compute a real number first"},
		{"stats object value", `emitStats({items: [{label: "Avg", value: {n: 1}}]})`, "needs value as a formatted string"},
		{"not an object", `emitTable("a,b")`, "pass a spec object"},
		{"empty markdown", `emitMarkdown("  ")`, "pass the markdown text"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, blocks := blocksSandbox(t)
			_, _, err := s.ExecuteTurn(tc.script, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
			if !strings.Contains(err.Error(), "nothing was shown") {
				t.Errorf("error does not say the block was withheld: %v", err)
			}
			if len(*blocks) != 0 {
				t.Errorf("a rejected spec was still emitted")
			}
		})
	}
}

func TestBlocksSparklineNeedsNoX(t *testing.T) {
	s, blocks := blocksSandbox(t)
	if _, _, err := s.ExecuteTurn(`emitChart({variant: "sparkline", data: [{v: 1}, {v: 3}], series: ["v"]})`, nil); err != nil {
		t.Fatalf("sparkline without x rejected: %v", err)
	}
	if len(*blocks) != 1 {
		t.Fatal("sparkline not emitted")
	}
}

func TestBlocksGuidanceReplacesTheDefault(t *testing.T) {
	p := ext.BlocksPack(ext.BlocksOptions{Guidance: "// Every number comes from sql.query()."})
	if !strings.Contains(p.Prompt, "sql.query()") || strings.Contains(p.Prompt, "never invent one") {
		t.Errorf("guidance not replaced:\n%s", p.Prompt)
	}
	if !strings.Contains(p.Prompt, "declare function emitChart(") {
		t.Error("declarations lost with custom guidance")
	}
}

func TestBlocksCarryAnID(t *testing.T) {
	s, blocks := blocksSandbox(t)
	_, _, err := s.ExecuteTurn(`
emitMarkdown("first", {id: "note"});
emitTable({id: "t", columns: ["a"], rows: [{a: 1}]});
`, nil)
	if err != nil {
		t.Fatalf("script: %v", err)
	}
	if (*blocks)[0].Payload["id"] != "note" || (*blocks)[1].Payload["id"] != "t" {
		t.Errorf("ids not carried: %s / %s", payloadJSON(t, (*blocks)[0]), payloadJSON(t, (*blocks)[1]))
	}
	if _, _, err := s.ExecuteTurn(`emitTable({id: 7, columns: ["a"], rows: [{a: 1}]})`, nil); err == nil || !strings.Contains(err.Error(), "id must be a non-empty string") {
		t.Errorf("numeric id accepted: %v", err)
	}
}

// A table past the cap is cut and says so; its first rows are still true.
func TestBlocksTruncateLongTables(t *testing.T) {
	s := sandbox.New(ext.BlocksPack(ext.BlocksOptions{MaxTableRows: 3}))
	var got sandbox.Event
	s.SetOnEvent(func(e sandbox.Event) {
		if e.Kind == sandbox.EventBlock {
			got = e
		}
	})
	_, _, err := s.ExecuteTurn(`var rows = []; for (var i = 0; i < 10; i++) rows.push({n: i}); emitTable({columns: ["n"], rows: rows});`, nil)
	if err != nil {
		t.Fatalf("script: %v", err)
	}
	j := payloadJSON(t, got)
	if !strings.Contains(j, `"rows":[{"n":0},{"n":1},{"n":2}]`) || !strings.Contains(j, `"truncated":true`) || !strings.Contains(j, `"totalRows":10`) {
		t.Errorf("table not cut and marked: %s", j)
	}
}

// A chart past the cap is refused: cut, it would be a different chart.
func TestBlocksRefuseOversizedCharts(t *testing.T) {
	s := sandbox.New(ext.BlocksPack(ext.BlocksOptions{MaxChartPoints: 5}))
	_, _, err := s.ExecuteTurn(`var d = []; for (var i = 0; i < 6; i++) d.push({x: i, y: i}); emitChart({variant: "line", data: d, x: "x", series: ["y"]});`, nil)
	if err == nil || !strings.Contains(err.Error(), "aggregate first") {
		t.Fatalf("oversized chart not refused: %v", err)
	}
	if p := ext.BlocksPack(ext.BlocksOptions{MaxChartPoints: 5}).Prompt; !strings.Contains(p, "At most 5 rows") {
		t.Errorf("prompt does not state the cap:\n%s", p)
	}
}

// The prompt names no help(): declaring it cost the demo most of its runs
// on a small model (see rareCharts). What the rarer variants need arrives
// in the error instead, so a wrong first try is one turn, not a guess.
func TestBlocksRareVariantErrorsCarryTheirShape(t *testing.T) {
	if p := ext.BlocksPack(ext.BlocksOptions{}).Prompt; strings.Contains(p, "help(") {
		t.Errorf("the blocks prompt points at help(), which the prompt does not declare:\n%s", p)
	}
	s, _ := blocksSandbox(t)
	_, _, err := s.ExecuteTurn(`emitChart({variant: "bubble", data: [{a: 1, b: 2, c: 3}], x: "a", series: ["b"]})`, nil)
	if err == nil || !strings.Contains(err.Error(), "size") || !strings.Contains(err.Error(), "point radius") {
		t.Errorf("a bubble without size should say what size is, got %v", err)
	}
	_, _, err = s.ExecuteTurn(`emitChart({variant: "bar", data: [{a: 1}], x: "z", series: ["a"]})`, nil)
	if err == nil || strings.Contains(err.Error(), "(bar:") {
		t.Errorf("a common variant's error should stay as it was, got %v", err)
	}
}

func TestBlocksChartPassesUnitAndHorizontalThrough(t *testing.T) {
	s, blocks := blocksSandbox(t)
	// A multi-byte unit of the full length is accepted: the cap counts
	// characters, not bytes.
	if _, _, err := s.ExecuteTurn(`emitChart({variant: "bar", data: [{r: "A", v: 1}], x: "r", series: ["v"], unit: "Mio. €€€", horizontal: true});
emitChart({variant: "line", data: [{r: "A", v: 1}], x: "r", series: ["v"], unit: "km/h", horizontal: false})`, nil); err != nil {
		t.Fatal(err)
	}
	if len(*blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(*blocks))
	}
	if got := payloadJSON(t, (*blocks)[0]); !strings.Contains(got, `"unit":"Mio. €€€"`) || !strings.Contains(got, `"horizontal":true`) {
		t.Errorf("bar payload lost unit/horizontal: %s", got)
	}
	if got := payloadJSON(t, (*blocks)[1]); !strings.Contains(got, `"unit":"km/h"`) {
		t.Errorf("line payload lost unit: %s", got)
	}
}
