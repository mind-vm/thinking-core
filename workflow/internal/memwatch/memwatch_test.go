package memwatch

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func fsWith(content string) fstest.MapFS {
	return fstest.MapFS{cgroupFile: {Data: []byte(content)}}
}

func TestLimit(t *testing.T) {
	for _, c := range []struct {
		name string
		fs   fstest.MapFS
		want uint64
		ok   bool
	}{
		{"bytes", fsWith("1073741824\n"), 1 << 30, true},
		{"max means none", fsWith("max\n"), 0, false},
		{"missing file means none", fstest.MapFS{}, 0, false},
		{"garbage means none", fsWith("lots"), 0, false},
		{"zero means none", fsWith("0"), 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := Limit(c.fs)
			if got != c.want || ok != c.ok {
				t.Fatalf("Limit = %d, %v; want %d, %v", got, ok, c.want, c.ok)
			}
		})
	}
}

func TestWatchFiresOnceAboveTheFraction(t *testing.T) {
	var cur atomic.Uint64
	cur.Store(100) // below 90% of 1000
	var fired atomic.Int32
	done := make(chan struct{})
	go func() {
		watch(context.Background(), time.Millisecond, 1000, 0.9, cur.Load, func() { fired.Add(1) })
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	if n := fired.Load(); n != 0 {
		t.Fatalf("fired %d times below the threshold", n)
	}
	cur.Store(901)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("never fired above the threshold")
	}
	if n := fired.Load(); n != 1 {
		t.Fatalf("fired %d times, want exactly 1", n)
	}
}

func TestWatchAtTheThresholdDoesNotFireAndContextEndsIt(t *testing.T) {
	var fired atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		watch(ctx, time.Millisecond, 1000, 0.9, func() uint64 { return 900 }, func() { fired.Add(1) })
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Watch ignored its context")
	}
	if fired.Load() != 0 {
		t.Fatal("fired at exactly the threshold")
	}
}
