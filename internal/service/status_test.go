package service

import (
	"context"
	"log/slog"
	"runtime"
	"slices"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
)

func TestCPUMeterCoversTheLastMinute(t *testing.T) {
	meter := &cpuMeter{}
	start := time.Now()
	cpus := time.Duration(runtime.GOMAXPROCS(0))
	// Busy for one minute, then idle for two.
	for second := 0; second <= 180; second += 5 {
		busy := time.Duration(min(second, 60)) * time.Second * cpus
		meter.record(cpuSample{at: start.Add(time.Duration(second) * time.Second), used: busy})
		first, last := meter.samples[0], meter.samples[len(meter.samples)-1]
		if window := last.at.Sub(first.at); second >= 60 && window != cpuWindow {
			t.Fatalf("after %d seconds the window is %s", second, window)
		}
		if second == 60 && last.used-first.used != time.Minute*cpus {
			t.Errorf("busy minute = %s", last.used-first.used)
		}
		if second == 180 && last.used != first.used {
			t.Errorf("idle minute = %s", last.used-first.used)
		}
	}
}

func TestProcessMemoryUsesTheLowestLimit(t *testing.T) {
	const host = "MemTotal:       1000 kB\nMemFree: 1 kB\n"
	for name, test := range map[string]struct {
		files map[string]string
		want  int64
	}{
		"host only":            {map[string]string{"proc/meminfo": host}, 1000 * 1024},
		"no limit in a group":  {map[string]string{"proc/meminfo": host, "proc/self/cgroup": "0::/app\n", "sys/fs/cgroup/app/memory.max": "max\n"}, 1000 * 1024},
		"service":              {map[string]string{"proc/meminfo": host, "proc/self/cgroup": "0::/system.slice/app\n", "sys/fs/cgroup/system.slice/app/memory.max": "4096\n"}, 4096},
		"limit on the parent":  {map[string]string{"proc/meminfo": host, "proc/self/cgroup": "0::/pod/app\n", "sys/fs/cgroup/pod/memory.max": "2048\n", "sys/fs/cgroup/pod/app/memory.max": "4096\n"}, 2048},
		"inside a container":   {map[string]string{"proc/meminfo": host, "proc/self/cgroup": "0::/\n", "sys/fs/cgroup/memory.max": "4096\n"}, 4096},
		"cgroup v1":            {map[string]string{"proc/meminfo": host, "proc/self/cgroup": "5:cpu:/x\n4:memory:/docker/abc\n", "sys/fs/cgroup/memory/memory.limit_in_bytes": "4096\n"}, 4096},
		"nothing is available": {nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			root := fstest.MapFS{}
			for path, content := range test.files {
				root[path] = &fstest.MapFile{Data: []byte(content)}
			}
			if _, got := processMemory(root); got != test.want {
				t.Errorf("limit = %d, want %d", got, test.want)
			}
		})
	}
}

func TestSlowTotalsAreThereForALaterRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := NewStatusService(StatusDeps{Logger: slog.New(slog.DiscardHandler)})
		defer service.Close()
		var kept keptTotals[int]
		reads := 0
		// The first read takes three seconds, and later ones never end.
		read := func(ctx context.Context) (int, error) {
			reads++
			if reads == 1 {
				time.Sleep(3 * time.Second)
				return 7, nil
			}
			<-ctx.Done()
			return 0, ctx.Err()
		}
		ask := func() *int { return loadTotals(t.Context(), service, "test", &kept, read) }

		if got := ask(); got != nil {
			t.Fatalf("after two seconds = %d", *got)
		}
		if got := ask(); got == nil || *got != 7 || reads != 1 {
			t.Fatalf("a second request = %v after %d reads", got, reads)
		}
		time.Sleep(2 * time.Minute)
		started := time.Now()
		if got := ask(); got == nil || *got != 7 || time.Since(started) != statusTimeout {
			t.Errorf("older totals = %v after %s", got, time.Since(started))
		}
		time.Sleep(statusTotalsOldest)
		if got := ask(); got != nil {
			t.Errorf("totals that are too old = %d", *got)
		}
	})
}

func TestFullProjectsAreGrouped(t *testing.T) {
	project := func(name string, personal bool, used int64) StatusProject {
		return StatusProject{Name: name, Personal: personal, Bytes: used, LimitBytes: 100}
	}
	var got []string
	for _, full := range [][]StatusProject{
		nil,
		{project("A", false, 95)},
		{project("A", false, 100), project("B's workspace", true, 99)},
		{project("A", false, 100), project("B", false, 95)},
		{project("A", true, 100), project("B", true, 120)},
	} {
		for _, problem := range fullProjects(full) {
			got = append(got, problem.Title+" "+problem.URL)
		}
	}
	want := []string{
		"A is almost full /admin/projects",
		"A is full /admin/projects", "B's workspace is almost full /admin/personal-workspaces",
		"2 projects are full or almost full /admin/projects",
		"2 personal workspaces are full /admin/personal-workspaces",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
