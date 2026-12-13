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
	if err := checkTriggers(&d); err != nil {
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
			err := checkTriggers(&d)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one mentioning %q", err, c.want)
			}
		})
	}
	ok := Definition{ID: "w", Kind: KindWorkflow, Triggers: Triggers{Webhook: &WebhookTrigger{Start: true, Signals: []string{"paid"}}}}
	if err := checkTriggers(&ok); err != nil {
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

// DST is documented, not decided: these tests pin what robfig/cron v3.0.1
// does on the two Europe/Berlin changeovers, so that an upgrade that changes
// it is a test failure and not a surprise at 03:00.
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
	// Spring forward 2026-03-29: 02:00 CET jumps to 03:00 CEST, so 02:30
	// does not exist that day. robfig skips a time that does not exist
	// (it does not move it to 03:30): the day has no fire.
	eq("02:30 on the spring day is skipped", fires("30 2 * * *", "2026-03-28T00:00:00Z", 3),
		"2026-03-28T01:30:00Z", "2026-03-30T00:30:00Z", "2026-03-31T00:30:00Z")
	// An hourly schedule has no gap: 01:00 CET, then 03:00 CEST.
	eq("hourly crosses the spring gap", fires("0 * * * *", "2026-03-29T00:00:00Z", 3),
		"2026-03-29T01:00:00Z", "2026-03-29T02:00:00Z", "2026-03-29T03:00:00Z")
	// Fall back 2026-10-25: 03:00 CEST becomes 02:00 CET, so 02:30 happens
	// twice. robfig fires it twice (CEST, then CET: 00:30Z and 01:30Z), so a
	// daily 02:30 schedule starts two instances that day, one per slot.
	eq("02:30 on the autumn day fires twice", fires("30 2 * * *", "2026-10-24T00:00:00Z", 3),
		"2026-10-24T00:30:00Z", "2026-10-25T00:30:00Z", "2026-10-25T01:30:00Z")
	// Hourly fires through the repeated hour: 02:00 CEST and 02:00 CET are
	// two fires, one hour apart.
	eq("hourly through the repeated hour", fires("0 * * * *", "2026-10-25T00:00:00Z", 3),
		"2026-10-25T01:00:00Z", "2026-10-25T02:00:00Z", "2026-10-25T03:00:00Z")
}
