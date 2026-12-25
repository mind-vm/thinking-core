package workflow

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCheckTriggers_AcceptsAndNormalizes(t *testing.T) {
	d := Definition{ID: "w", Kind: KindWorkflow, Triggers: Triggers{Cron: []CronTrigger{
		{Name: "nightly", Schedule: "0 3 * * *"},
		{Name: "hourly", Schedule: "@hourly", TZ: "Europe/Berlin", Overlap: "allow", Missed: "skip", Input: json.RawMessage(`{ "b":1, "a":2 }`)},
		{Name: "every5", Schedule: "@every 5m"},
	}}}
	if err := checkTriggers(&d, javaScript{}); err != nil {
		t.Fatal(err)
	}
	c := d.Triggers.Cron
	if c[0].TZ != "UTC" || c[0].Overlap != "skip" || c[0].Missed != "once" || string(c[0].Input) != "null" {
		t.Errorf("defaults not filled: %+v", c[0])
	}
	if string(c[1].Input) != `{"a":2,"b":1}` {
		t.Errorf("input not canonical: %s", c[1].Input)
	}
}

func TestCheckTriggers_Refusals(t *testing.T) {
	many := make([]CronTrigger, 11)
	for i := range many {
		many[i] = CronTrigger{Name: "t" + strings.Repeat("a", i), Schedule: "@daily"}
	}
	cases := map[string]struct {
		kind string
		t    Triggers
		want string
	}{
		"agent":          {KindAgent, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "@daily"}}}, "belong to a workflow"},
		"six fields":     {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "0 0 3 * * *"}}}, "schedule"},
		"CRON_TZ":        {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "CRON_TZ=Asia/Tokyo 0 3 * * *"}}}, "CRON_TZ"},
		"TZ=":            {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "TZ=Asia/Tokyo 0 3 * * *"}}}, "CRON_TZ"},
		"bad tz":         {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "@daily", TZ: "Mars/Base"}}}, "IANA"},
		"Local":          {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "@daily", TZ: "Local"}}}, "Local"},
		"too fast":       {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "@every 10s"}}}, "shortest"},
		"empty":          {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: " "}}}, "empty"},
		"never fires":    {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "0 0 31 2 *"}}}, "schedule"},
		"bad name":       {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "A b", Schedule: "@daily"}}}, "name"},
		"duplicate":      {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "@daily"}, {Name: "a", Schedule: "@daily"}}}, "twice"},
		"overlap":        {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "@daily", Overlap: "queue"}}}, "overlap"},
		"missed":         {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "@daily", Missed: "all"}}}, "missed"},
		"input not json": {KindWorkflow, Triggers{Cron: []CronTrigger{{Name: "a", Schedule: "@daily", Input: json.RawMessage(`{`)}}}, "JSON"},
		"more than ten":  {KindWorkflow, Triggers{Cron: many}, "over the 10"},
		"empty webhook":  {KindWorkflow, Triggers{Webhook: &WebhookTrigger{}}, "neither"},
		"signal name":    {KindWorkflow, Triggers{Webhook: &WebhookTrigger{Signals: []string{"no good"}}}, "not a name"},
		"signal twice":   {KindWorkflow, Triggers{Webhook: &WebhookTrigger{Signals: []string{"paid", "paid"}}}, "twice"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			d := Definition{ID: "w", Kind: c.kind, Triggers: c.t}
			err := checkTriggers(&d, javaScript{})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one mentioning %q", err, c.want)
			}
		})
	}
	notDeclared := Definition{ID: "w", Kind: KindWorkflow, Code: `return signal("paid");`, Triggers: Triggers{Webhook: &WebhookTrigger{Signals: []string{"paid", "refunded"}}}}
	if err := checkTriggers(&notDeclared, javaScript{}); err == nil || !strings.Contains(err.Error(), `"refunded"`) || !strings.Contains(err.Error(), "declared: paid") {
		t.Errorf("a signal the code never waits for: %v", err)
	}
	ok := Definition{ID: "w", Kind: KindWorkflow, Code: `return signal("paid");`, Triggers: Triggers{Webhook: &WebhookTrigger{Start: true, Signals: []string{"paid"}}}}
	if err := checkTriggers(&ok, javaScript{}); err != nil {
		t.Errorf("a webhook trigger is refused: %v", err)
	}
}

func TestNextFires(t *testing.T) {
	got, err := NextFires(CronTrigger{Name: "a", Schedule: "30 2 * * *"}, mustTime(t, "2026-01-01T02:30:00Z"), 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2026-01-02T02:30:00Z", "2026-01-03T02:30:00Z", "2026-01-04T02:30:00Z"}
	for i, w := range want {
		if !got[i].Equal(mustTime(t, w)) {
			t.Errorf("fire %d = %s, want %s", i, got[i].Format(time.RFC3339), w)
		}
	}
}

// A schedule with a fixed hour is a wall-clock time (Vixie cron): once a day
// through both Berlin changeovers. One over every hour counts instants. This
// pins both, and the star bit the choice reads from robfig.
func TestNextFires_DSTBerlin(t *testing.T) {
	fires := func(sched, from string, n int) []string {
		t.Helper()
		got, err := NextFires(CronTrigger{Name: "a", Schedule: sched, TZ: "Europe/Berlin"}, mustTime(t, from), n)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(got))
		for i, g := range got {
			out[i] = g.Format(time.RFC3339)
		}
		return out
	}
	eq := func(name string, got []string, want ...string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s:\n got %v\nwant %v", name, got, want)
		}
	}
	// Spring forward 2026-03-29: 02:30 does not exist. The day still has its
	// run, at 03:30 CEST (01:30Z), the same instant as the day before.
	eq("02:30 on the spring day runs at 03:30", fires("30 2 * * *", "2026-03-28T00:00:00Z", 3),
		"2026-03-28T01:30:00Z", "2026-03-29T01:30:00Z", "2026-03-30T00:30:00Z")
	// From inside the shifted slot's own hour: the slot after 03:10 is 03:30.
	eq("a start from 03:10 CEST still finds the shifted 03:30", fires("30 2 * * *", "2026-03-29T01:10:00Z", 2),
		"2026-03-29T01:30:00Z", "2026-03-30T00:30:00Z")
	// 02:00 is moved to 03:00, where 03:00 already is: one run, not two.
	eq("02:00 and 03:00 on the spring day are one run", fires("0 2,3 * * *", "2026-03-29T00:00:00Z", 2),
		"2026-03-29T01:00:00Z", "2026-03-30T00:00:00Z")
	// Fall back 2026-10-25: 02:30 happens twice; the first is the run.
	eq("02:30 on the autumn day runs once", fires("30 2 * * *", "2026-10-24T00:00:00Z", 3),
		"2026-10-24T00:30:00Z", "2026-10-25T00:30:00Z", "2026-10-26T01:30:00Z")
	// Over every hour the schedule counts instants: hourly keeps going through
	// the gap and fires in both repeated hours.
	eq("hourly crosses the spring gap", fires("0 * * * *", "2026-03-29T00:00:00Z", 3),
		"2026-03-29T01:00:00Z", "2026-03-29T02:00:00Z", "2026-03-29T03:00:00Z")
	eq("hourly through the repeated hour", fires("0 * * * *", "2026-10-25T00:00:00Z", 3),
		"2026-10-25T01:00:00Z", "2026-10-25T02:00:00Z", "2026-10-25T03:00:00Z")
	eq("*/2 hours counts instants too", fires("0 */2 * * *", "2026-10-25T00:00:00Z", 2),
		"2026-10-25T01:00:00Z", "2026-10-25T03:00:00Z") // 02:00 CET (the repeated hour), 04:00 CET
}

func TestSlots_StarBit(t *testing.T) {
	cases := map[string]bool{ // schedule: reads the wall clock
		"30 2 * * *": true, "0 2,3 * * *": true, "@daily": true, "*/15 2 * * *": true,
		"0 * * * *": false, "0 */2 * * *": false, "@hourly": false, "@every 5m": false,
	}
	for spec, wall := range cases {
		s, err := CronTrigger{Name: "a", Schedule: spec, TZ: "Europe/Berlin"}.parse()
		if err != nil {
			t.Fatal(err)
		}
		if got := s.wall != nil; got != wall {
			t.Errorf("%s: wall-clock = %v, want %v", spec, got, wall)
		}
	}
}
