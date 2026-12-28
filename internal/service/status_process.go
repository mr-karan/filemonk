package service

import (
	"io/fs"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cpuSampleInterval = 5 * time.Second
	cpuWindow         = time.Minute
)

// cpuMeter measures this process's CPU use over the last minute.
type cpuMeter struct {
	mu      sync.Mutex
	samples []cpuSample
	stop    chan struct{}
	stopped sync.WaitGroup
	once    sync.Once
}

type cpuSample struct {
	at   time.Time
	used time.Duration
}

func startCPUMeter() *cpuMeter {
	m := &cpuMeter{stop: make(chan struct{})}
	m.sample(time.Now())
	m.stopped.Go(func() {
		ticker := time.NewTicker(cpuSampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-m.stop:
				return
			case now := <-ticker.C:
				m.sample(now)
			}
		}
	})
	return m
}

func (m *cpuMeter) Close() {
	m.once.Do(func() { close(m.stop) })
	m.stopped.Wait()
}

func (m *cpuMeter) sample(now time.Time) {
	if used, ok := processCPUTime(); ok {
		m.record(cpuSample{at: now, used: used})
	}
}

func (m *cpuMeter) record(next cpuSample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.samples = append(m.samples, next)
	// Keep one sample from before the window, so that the window is full.
	for len(m.samples) > 2 && next.at.Sub(m.samples[1].at) >= cpuWindow {
		m.samples = m.samples[1:]
	}
}

// percent is the share of the CPUs that the process may use. A server that
// just started is measured since then.
func (m *cpuMeter) percent() *float64 {
	m.sample(time.Now())
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.samples) < 2 {
		return nil
	}
	first, last := m.samples[0], m.samples[len(m.samples)-1]
	available := last.at.Sub(first.at) * time.Duration(runtime.GOMAXPROCS(0))
	if available <= 0 {
		return nil
	}
	percent := min(100, 100*float64(last.used-first.used)/float64(available))
	return &percent
}

// processMemory returns the memory this process holds and the most it may use:
// the limit of its container or service, or else the memory of the host. Both
// are zero where the system does not say.
func processMemory(root fs.FS) (used, limit int64) {
	if fields := strings.Fields(readSystemFile(root, "proc/self/statm")); len(fields) > 1 {
		pages, _ := strconv.ParseInt(fields[1], 10, 64)
		used = pages * int64(os.Getpagesize())
	}
	for line := range strings.Lines(readSystemFile(root, "proc/meminfo")) {
		if value, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			kilobytes, _ := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "kB")), 10, 64)
			limit = kilobytes * 1024
		}
	}
	for line := range strings.Lines(readSystemFile(root, "proc/self/cgroup")) {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		base, file := "sys/fs/cgroup", "memory.max"
		if parts[1] == "memory" { // cgroup v1
			base, file = "sys/fs/cgroup/memory", "memory.limit_in_bytes"
		} else if parts[1] != "" {
			continue
		}
		// Any parent can hold the limit. Inside a container the path can name
		// a group that only the host sees, and the limit is then at the top.
		for group := path.Clean("/" + parts[2]); ; group = path.Dir(group) {
			value, err := strconv.ParseInt(strings.TrimSpace(readSystemFile(root, path.Join(base, group, file))), 10, 64)
			if err == nil && value > 0 && (limit == 0 || value < limit) {
				limit = value
			}
			if group == "/" {
				break
			}
		}
	}
	return used, limit
}

func readSystemFile(root fs.FS, name string) string {
	data, _ := fs.ReadFile(root, name)
	return string(data)
}
