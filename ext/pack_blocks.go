package ext

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mind-vm/thinking-core/sandbox"
)

// BlocksOptions configures BlocksPack.
type BlocksOptions struct {
	// Guidance replaces the instruction above the declarations — where the
	// numbers in a block must come from, and how the run should end. The
	// default names no data source; an application that has one (a SQL
	// pack, a domain core) says so here, because "never invent a number"
	// lands harder when the prompt names where the real ones live.
	Guidance string

	// MaxTableRows caps the rows one table carries. Zero uses 500. A
	// block bypasses the model's context on its way to the client — that
	// is the point — so nothing else stops a script from streaming fifty
	// thousand rows into a browser. Past the cap the table is cut, not
	// refused: its first rows are still true, and the payload says so
	// with truncated and totalRows.
	MaxTableRows int

	// MaxChartPoints caps the rows one chart plots. Zero uses 1000. Past
	// it the chart is refused rather than cut, because a chart drawn from
	// the first thousand rows is a different chart; the error asks for
	// aggregation, which is what an unreadable chart needed anyway.
	MaxChartPoints int
}

func (o BlocksOptions) maxTableRows() int {
	if o.MaxTableRows <= 0 {
		return 500
	}
	return o.MaxTableRows
}

func (o BlocksOptions) maxChartPoints() int {
	if o.MaxChartPoints <= 0 {
		return 1000
	}
	return o.MaxChartPoints
}

const defaultBlocksGuidance = `// Present results as blocks the UI renders, then finish with a short text summary.
// Every number in a block must come from data a script read or computed — never invent one.
// Prefer a chart or a table over a wall of text.`

// BlocksPack lets a script show results as typed render blocks — markdown,
// a table, a chart, a panel of figures — each a sandbox.EventBlock on the
// run's stream with the spec as its Payload and the block type as its
// Summary. agentrun carries it to a client as a sandbox_event; drawing it is
// the client's job, and this package depends on no UI.
//
// The payload shapes are process-mining's (studio-apps), which drew them
// with Mantine first: an application already rendering those blocks can
// switch to this pack without touching its frontend, and keep its domain
// blocks (a process map, a calendar) in a pack of its own.
//
// What it adds over passing the object through is a check, before emitting,
// for the specs a renderer would draw wrong without complaint: a chart whose
// x or series names a column no row has draws an empty plot, a table column
// no row carries draws an empty column, and a figure's numeric value reads
// as no value at all to a renderer that expects the pre-formatted string the
// contract promises. Each of those is a number the agent computed and the
// reader never saw, so it throws instead — one turn for the agent to fix,
// rather than a wrong answer it believes it gave. Numeric figure values are
// the exception: those are converted, since the intent is unambiguous.
//
// Blocks do not end the run. A script can emit several, across turns, and
// the user watches them arrive while the agent is still working. A block
// given an id replaces the earlier block with that id instead of adding
// one, so a follow-up that revises a chart does not leave two of it on the
// page, and a table can grow in place as a long job finds rows. The id is
// only carried; replacing is the client's half of the contract.
func BlocksPack(opts BlocksOptions) sandbox.Pack {
	guidance := opts.Guidance
	if guidance == "" {
		guidance = defaultBlocksGuidance
	}
	prompt := strings.NewReplacer("{{rows}}", strconv.Itoa(opts.maxTableRows()), "{{points}}", strconv.Itoa(opts.maxChartPoints()))
	return sandbox.Pack{
		Name:        "blocks",
		Description: "Show results as render blocks — emitTable, emitChart, emitStats, emitMarkdown",
		Prompt: prompt.Replace("// --- Render blocks (rich output for the UI) ---\n" + guidance + `
// Every block takes an optional id: emitting again with the same id REPLACES that block
// (revise a chart, grow a table in place) instead of adding another. Reuse ids in follow-ups.
declare function emitMarkdown(markdown: string, opts?: { id?: string }): void;
/** rows are objects keyed by the column names. Tables over ` + "{{rows}}" + ` rows are cut and marked truncated. */
declare function emitTable(spec: { id?: string; title?: string; columns: string[]; rows: Record<string, any>[] }): void;
/** A chart over rows. Common variants: bar (compare across categories),
 * line/area (trend over time), donut/pie (parts of a whole, single series).
 * x = category / x-axis column; series = value column(s); both must be keys of the rows.
 * unit: short plain text ("EUR", "km/h", "%") written after numbers on the value axis, in tooltips,
 * labels and the table; ignored for percent charts (donut/pie).
 * horizontal: bar charts only; lays the bars out sideways so long category names stay readable.
 * At most ` + "{{points}}" + ` rows — aggregate (by month, by category) before charting more. */
declare function emitChart(spec: { id?: string; title?: string; variant: "bar" | "line" | "area" | "composite" | "donut" | "pie" | "radialBar" | "funnel" | "radar" | "scatter" | "bubble" | "sparkline" | "heatmap"; data: Record<string, any>[]; x: string; series: string[]; size?: string; types?: Record<string, "bar" | "line" | "area">; unit?: string; horizontal?: boolean }): void;
/** Headline figures (KPIs) in a grid. value is the formatted string to show; unit an optional
 * suffix ("%", "EUR"); delta an optional change as a fraction (0.12 => +12%) driving an up/down badge. */
declare function emitStats(spec: { id?: string; title?: string; cols?: number; items: { label: string; value: string; unit?: string; delta?: number; hint?: string }[] }): void;`),
		HelpEntries: map[string]string{
			"emitMarkdown": "emitMarkdown(md) — show a short markdown block.",
			"emitTable":    "emitTable({columns, rows, title?}) — show a table; rows are objects keyed by the column names.",
			"emitChart":    "emitChart({variant, data, x, series, title?}) — show a chart over rows. Common variants: bar/line/area/donut/pie; help('charts') has the rest.",
			"emitStats":    "emitStats({items, title?, cols?}) — show a grid of headline figures (KPIs).",
			"charts":       chartsHelp(),
		},
		Funcs: []sandbox.FuncSpec{
			{
				Name:  "emitMarkdown",
				Class: sandbox.Compute,
				Handler: func(c sandbox.Call) (any, error) {
					md := c.Arg(0)
					if md == nil || strings.TrimSpace(c.String(0)) == "" {
						return nil, fmt.Errorf("emitMarkdown: pass the markdown text as a string — nothing was shown")
					}
					payload := map[string]any{"markdown": c.String(0)}
					if o := c.Map(1); o != nil {
						if err := checkID(o); err != nil {
							return nil, fmt.Errorf("emitMarkdown: %w — nothing was shown", err)
						}
						if id, ok := o["id"]; ok {
							payload["id"] = id
						}
					}
					c.Sandbox().Emit(sandbox.Event{Kind: sandbox.EventBlock, Summary: "markdown", Payload: payload})
					return nil, nil
				},
			},
			blockFunc("emitTable", "table", func(spec map[string]any) (map[string]any, error) {
				return checkTable(spec, opts.maxTableRows())
			}),
			blockFunc("emitChart", "chart", func(spec map[string]any) (map[string]any, error) {
				return checkChart(spec, opts.maxChartPoints())
			}),
			blockFunc("emitStats", "stats", checkStats),
		},
	}
}

// blockFunc is one of the emit* primitives: it checks the spec and puts a
// block on the event stream for a rich UI. Compute — nothing leaves the run
// but the event.
func blockFunc(name, blockType string, check func(map[string]any) (map[string]any, error)) sandbox.FuncSpec {
	return sandbox.FuncSpec{
		Name:  name,
		Class: sandbox.Compute,
		Handler: func(c sandbox.Call) (any, error) {
			spec, err := blockSpec(c)
			if err == nil {
				err = checkID(spec)
			}
			if err == nil {
				spec, err = check(spec)
			}
			if err != nil {
				// One line: the loop keeps only the first line of a
				// script error.
				return nil, fmt.Errorf("%s: %w — nothing was shown", name, err)
			}
			c.Sandbox().Emit(sandbox.Event{Kind: sandbox.EventBlock, Summary: blockType, Payload: spec})
			return nil, nil
		},
	}
}

func blockSpec(c sandbox.Call) (map[string]any, error) {
	if c.Arg(0) == nil {
		return nil, fmt.Errorf("pass a spec object")
	}
	m, ok := c.Arg(0).(map[string]any)
	if !ok {
		return nil, fmt.Errorf("pass a spec object, not %T", c.Arg(0))
	}
	return m, nil
}

// checkID accepts a missing id or a non-empty string. A number would work
// as a key in a JS client and fail as one in a typed one; the contract
// says string, so the pack does.
func checkID(spec map[string]any) error {
	v, ok := spec["id"]
	if !ok {
		return nil
	}
	if s, ok := v.(string); !ok || s == "" {
		return fmt.Errorf("id must be a non-empty string")
	}
	return nil
}

func checkTable(spec map[string]any, maxRows int) (map[string]any, error) {
	columns, ok := stringList(spec["columns"])
	if !ok || len(columns) == 0 {
		return nil, fmt.Errorf("columns must be a non-empty array of column names")
	}
	rows, ok := objectList(spec["rows"])
	if !ok {
		return nil, fmt.Errorf("rows must be an array of objects keyed by the column names")
	}
	if len(rows) > 0 {
		have := keysOf(rows)
		for _, c := range columns {
			if !have[c] {
				return nil, fmt.Errorf("column %q is a key of no row, so it would show empty; the rows have %s", c, listKeys(have))
			}
		}
	}
	if len(rows) > maxRows {
		cut := make([]any, maxRows)
		for i := range cut {
			cut[i] = rows[i]
		}
		spec["rows"] = cut
		spec["truncated"] = true
		spec["totalRows"] = len(rows)
	}
	return spec, nil
}

// rareCharts is how each less common variant reads its fields. The prompt
// does not carry it: pointing the model at help('charts') meant declaring
// help(), and that one declaration sent gemini-3.5-flash-lite back to
// answering in its first script — 9 of 12 runs, against 0 of 12 without
// it, reproduced twice. A model that reaches for one of these and gets a
// field wrong learns the shape from the error instead, the one place it is
// sure to read it.
var rareCharts = []struct{ variant, usage string }{
	{"composite", `mix bar/line/area in one chart. x=category column, series=value columns; types maps a series name to "bar"|"line"|"area" (unmapped series default to bar).`},
	{"radar", "one spoke per x value, compare series across them. x=axis-label column, series=value columns."},
	{"scatter", "points on numeric x/y. x=numeric x column, series=[y column]."},
	{"bubble", "scatter with sized points. x=x column, series=[y column], size=value column for the point radius."},
	{"radialBar", "circular bars, one per category. x=label column, series=[value column]."},
	{"funnel", "stage drop-off. x=stage-label column, series=[value column]; pass rows already ordered by descending value."},
	{"sparkline", "tiny inline trend, no axes/labels. series=[value column] (x is ignored)."},
	{"heatmap", "calendar heatmap. x=date column (YYYY-MM-DD strings), series=[value column]."},
}

func chartsHelp() string {
	var b strings.Builder
	b.WriteString("charts — emitChart variants beyond bar/line/area/donut/pie. All take data (rows), x and series like the common ones, plus the noted extra fields:")
	for _, c := range rareCharts {
		fmt.Fprintf(&b, "\n  %-9s — %s", c.variant, c.usage)
	}
	return b.String()
}

func checkChart(spec map[string]any, maxPoints int) (map[string]any, error) {
	out, err := checkChartFields(spec, maxPoints)
	if err != nil {
		for _, c := range rareCharts {
			if spec["variant"] == c.variant {
				return nil, fmt.Errorf("%w (%s: %s)", err, c.variant, c.usage)
			}
		}
	}
	return out, err
}

func checkChartFields(spec map[string]any, maxPoints int) (map[string]any, error) {
	data, ok := objectList(spec["data"])
	if !ok || len(data) == 0 {
		return nil, fmt.Errorf("data must be a non-empty array of row objects")
	}
	if len(data) > maxPoints {
		return nil, fmt.Errorf("data has %d rows, more than the %d a chart can show legibly; aggregate first (by month, by category) or show a table", len(data), maxPoints)
	}
	series, ok := stringList(spec["series"])
	if !ok || len(series) == 0 {
		return nil, fmt.Errorf("series must be a non-empty array of value column names")
	}
	have := keysOf(data)
	x, _ := spec["x"].(string)
	// sparkline ignores x; every other variant plots against it.
	if spec["variant"] != "sparkline" {
		if x == "" {
			return nil, fmt.Errorf("x must name the category / x-axis column; the rows have %s", listKeys(have))
		}
		if !have[x] {
			return nil, fmt.Errorf("x %q is a key of no row, so the chart would draw empty; the rows have %s", x, listKeys(have))
		}
	}
	for _, s := range series {
		if !have[s] {
			return nil, fmt.Errorf("series %q is a key of no row, so the chart would draw empty; the rows have %s", s, listKeys(have))
		}
	}
	if spec["variant"] == "bubble" {
		if size, _ := spec["size"].(string); !have[size] {
			return nil, fmt.Errorf("size %q is a key of no row, so every bubble would draw the same; the rows have %s", size, listKeys(have))
		}
	}
	if v, present := spec["unit"]; present && v != nil {
		u, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("unit must be a short string such as \"EUR\" or \"km/h\", not %T; drop it if the values have no unit", v)
		}
		// The unit is repeated on every tick, label and cell, so a long one
		// (a sentence, a description) crowds the axis out; the title is where
		// a long explanation belongs.
		if n := utf8.RuneCountInString(u); n > maxChartUnitRunes {
			return nil, fmt.Errorf("unit %q is %d characters, more than the %d that fit beside a number; use a short symbol (\"EUR\", \"km/h\") and put the explanation in the title", u, n, maxChartUnitRunes)
		}
	}
	if v, present := spec["horizontal"]; present && v != nil {
		h, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("horizontal must be true or false, not %T", v)
		}
		if h && spec["variant"] != "bar" {
			return nil, fmt.Errorf("horizontal only applies to bar charts, not %v; use variant \"bar\" or drop horizontal", spec["variant"])
		}
	}
	return spec, nil
}

// maxChartUnitRunes caps emitChart's unit: long enough for "EUR", "km/h",
// "Mio. EUR", short enough to sit after a number on an axis tick.
const maxChartUnitRunes = 8

func checkStats(spec map[string]any) (map[string]any, error) {
	items, ok := objectList(spec["items"])
	if !ok || len(items) == 0 {
		return nil, fmt.Errorf("items must be a non-empty array of {label, value}")
	}
	out := make([]any, len(items))
	for i, it := range items {
		label, _ := it["label"].(string)
		if label == "" {
			return nil, fmt.Errorf("items[%d] has no label", i)
		}
		switch v := it["value"].(type) {
		case string:
		case int64:
			it["value"] = strconv.FormatInt(v, 10)
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("items[%d] (%q) has value %v — compute a real number first", i, label, v)
			}
			it["value"] = strconv.FormatFloat(v, 'f', -1, 64)
		default:
			return nil, fmt.Errorf("items[%d] (%q) needs value as a formatted string, e.g. \"1,240.50\"", i, label)
		}
		out[i] = it
	}
	spec["items"] = out
	return spec, nil
}

// stringList and objectList accept the shapes goja's Export produces for a
// JS array — []any, or a typed slice when every element shares a type.
func stringList(v any) ([]string, bool) {
	switch l := v.(type) {
	case []string:
		return l, true
	case []any:
		out := make([]string, 0, len(l))
		for _, e := range l {
			s, ok := e.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

func objectList(v any) ([]map[string]any, bool) {
	switch l := v.(type) {
	case []map[string]any:
		return l, true
	case []any:
		out := make([]map[string]any, 0, len(l))
		for _, e := range l {
			m, ok := e.(map[string]any)
			if !ok {
				return nil, false
			}
			out = append(out, m)
		}
		return out, true
	}
	return nil, false
}

func keysOf(rows []map[string]any) map[string]bool {
	have := map[string]bool{}
	for _, r := range rows {
		for k := range r {
			have[k] = true
		}
	}
	return have
}

func listKeys(have map[string]bool) string {
	keys := make([]string, 0, len(have))
	for k := range have {
		keys = append(keys, strconv.Quote(k))
	}
	slices.Sort(keys)
	if len(keys) == 0 {
		return "no keys at all"
	}
	return strings.Join(keys, ", ")
}
