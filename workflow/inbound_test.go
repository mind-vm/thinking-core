package workflow

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseInboundSignature(t *testing.T) {
	v := strings.Repeat("ab", 32)
	if tt, sigs, ok := parseInboundSignature("t=100,v1=" + v + ", v1=" + v); !ok || tt != 100 || len(sigs) != 2 {
		t.Errorf("good header: %d %d %v", tt, len(sigs), ok)
	}
	for _, bad := range []string{"", "t=1", "v1=" + v, "t=x,v1=" + v, "t=0,v1=" + v, "t=1,v1=zz", "t=1,v1=ab", "t=1,t=2,v1=" + v,
		"t=1,v2=" + v, "t=1,v1=" + v + ",junk", "t=1,v1=" + v + ",v1=" + v + ",v1=" + v + ",v1=" + v + ",v1=" + v,
		"t=1,v1=" + v + strings.Repeat(",x=y", 1000)} {
		if _, _, ok := parseInboundSignature(bad); ok {
			t.Errorf("%.40q was accepted", bad)
		}
	}
}

func TestVerifyInbound(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	body := []byte(`{"a":1}`)
	sig := func(secret string, tt int64, id string, b []byte) [][]byte {
		return [][]byte{inboundMAC(secret, tt, id, b)}
	}
	ts := now.Unix()
	if !verifyInbound([]string{"x", "s"}, "id", ts, body, sig("s", ts, "id", body), now) {
		t.Error("the right secret of two was refused")
	}
	for name, ok := range map[string]bool{
		"wrong secret": verifyInbound([]string{"x"}, "id", ts, body, sig("s", ts, "id", body), now),
		"other id":     verifyInbound([]string{"s"}, "id2", ts, body, sig("s", ts, "id", body), now),
		"other body":   verifyInbound([]string{"s"}, "id", ts, []byte("{}"), sig("s", ts, "id", body), now),
		"stale":        verifyInbound([]string{"s"}, "id", ts-301, body, sig("s", ts-301, "id", body), now),
		"future":       verifyInbound([]string{"s"}, "id", ts+301, body, sig("s", ts+301, "id", body), now),
		"no secrets":   verifyInbound(nil, "id", ts, body, sig("s", ts, "id", body), now),
	} {
		if ok {
			t.Errorf("%s verified", name)
		}
	}
	if !verifyInbound([]string{"s"}, "id", ts-300, body, sig("s", ts-300, "id", body), now) {
		t.Error("the edge of the window was refused")
	}
}

func TestInboundFixedID(t *testing.T) {
	a, b := inboundFixedID("t", "m1"), inboundFixedID("t", "m1")
	if a != b || a == inboundFixedID("t", "m2") || a == inboundFixedID("u", "m1") || !uuidRe.MatchString(a) {
		t.Errorf("ids: %s %s", a, b)
	}
	if _, err := hex.DecodeString(strings.ReplaceAll(a, "-", "")); err != nil {
		t.Error(err)
	}
}

// The sweep drops ids after seven days and keeps the younger ones: a sender's
// retry within that time must still find its answer.
func TestInboundMessagesArePurged(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	for i, age := range []time.Duration{8 * 24 * time.Hour, 6 * 24 * time.Hour} {
		if _, err := r.pool.Exec(ctx, `INSERT INTO inbound_messages (tenant_id, message_id, body_hash, response, received_at) VALUES ($1, $2, '\x00', '{}', $3)`,
			r.tenant.ID, fmt.Sprint("m", i), time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.eng.purgeInboundMessages(ctx); err != nil || n != 1 {
		t.Fatalf("purged %d, %v", n, err)
	}
	if n := r.count(`SELECT count(*) FROM inbound_messages WHERE message_id = 'm1'`); n != 1 {
		t.Error("the young message was purged")
	}
}
