//go:build !linux

package ingest

import (
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
)

type systemSampler struct{ previous cpu.TimesStat }

func newSystemSampler() *systemSampler { return &systemSampler{} }

func (s *systemSampler) cpuUsage() (float64, error) {
	times, err := cpu.Times(false)
	if err != nil || len(times) == 0 {
		return 0, err
	}
	total := func(t cpu.TimesStat) float64 {
		return t.User + t.Nice + t.System + t.Idle + t.Iowait + t.Irq + t.Softirq + t.Steal
	}
	elapsed := total(times[0]) - total(s.previous)
	idle := times[0].Idle + times[0].Iowait - s.previous.Idle - s.previous.Iowait
	s.previous = times[0]
	if elapsed <= 0 {
		return 0, nil
	}
	return max(0, min(100, (elapsed-idle)*100/elapsed)), nil
}

func (*systemSampler) memory() (float64, float64, error) {
	stats, err := mem.VirtualMemory()
	if err != nil {
		return 0, 0, err
	}
	return float64(stats.Used), float64(stats.Available), nil
}
