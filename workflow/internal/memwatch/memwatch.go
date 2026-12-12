// Package memwatch keeps a worker inside the memory its container gives it.
//
// A script that allocates without end would otherwise grow the process until
// the kernel kills it, which loses every phase running in it. The watchdog
// exits first, on purpose, so the shutdown is ours and the phase counter in
// the database can tell a crash from a deploy.
//
// It has no build tags: the cgroup file is read through an fs.FS, so the
// parsing is tested on every platform, and on a host with no cgroup the limit
// is simply absent.
package memwatch

import (
	"context"
	"io/fs"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"
)

// cgroupFile is where a cgroup v2 container reads its memory limit, relative
// to the root of the filesystem fsys passed to Limit.
const cgroupFile = "sys/fs/cgroup/memory.max"

// Limit is the container's memory limit in bytes. ok is false when there is
// none: the file is missing (not Linux, or cgroup v1), says "max", or is
// unreadable. Guessing a limit would kill a healthy process, so every doubt
// means no limit.
func Limit(fsys fs.FS) (limit uint64, ok bool) {
	b, err := fs.ReadFile(fsys, cgroupFile)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

// Apply makes the garbage collector work harder as the process nears the
// limit, so it frees memory before the watchdog has to give up. It leaves
// alone a GOMEMLIMIT the operator set: that is a deliberate choice.
func Apply(limit uint64) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	debug.SetMemoryLimit(int64(limit / 10 * 8))
}

// Sample is the memory the Go runtime holds from the operating system, the
// figure that is comparable with a cgroup limit.
func Sample() uint64 {
	s := []metrics.Sample{{Name: "/memory/classes/total:bytes"}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}

// Watch samples once a second and calls onExceed once, when a sample passes
// frac of limit, then returns. It returns without calling it when ctx ends.
// sample is a parameter so a test can drive it without allocating gigabytes.
func Watch(ctx context.Context, limit uint64, frac float64, sample func() uint64, onExceed func()) {
	watch(ctx, time.Second, limit, frac, sample, onExceed)
}

func watch(ctx context.Context, every time.Duration, limit uint64, frac float64, sample func() uint64, onExceed func()) {
	threshold := uint64(float64(limit) * frac)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if sample() > threshold {
				onExceed()
				return
			}
		}
	}
}
