package ingest

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type systemSampler struct {
	last        time.Time
	total, idle uint64
	usage       float64
}

func newSystemSampler() *systemSampler { return &systemSampler{} }

func (s *systemSampler) cpuUsage() (float64, error) {
	now := time.Now()
	if now.Sub(s.last) < 200*time.Millisecond {
		return s.usage, nil
	}
	file, err := os.Open("/proc/stat")
	if err != nil {
		return 0, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("missing CPU counters")
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) < 9 || fields[0] != "cpu" {
		return 0, fmt.Errorf("invalid CPU counters")
	}
	var times [8]uint64
	var total uint64
	for i := range times {
		times[i], err = strconv.ParseUint(fields[i+1], 10, 64)
		if err != nil {
			return 0, err
		}
		total += times[i]
	}
	idle := times[3] + times[4]
	previousTotal, previousIdle := min(total, s.total), min(idle, s.idle)
	deltaTotal, deltaIdle := total-previousTotal, idle-previousIdle
	s.usage = 0
	if deltaTotal > 0 {
		s.usage = float64(float32(deltaTotal-min(deltaTotal, deltaIdle)) / float32(deltaTotal) * 100)
	}
	s.total, s.idle, s.last = total, idle, now
	return s.usage, nil
}

func (*systemSampler) memory() (used, available float64, err error) {
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	defer file.Close()
	var total, free uint64
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total, err = strconv.ParseUint(fields[1], 10, 64)
		case "MemAvailable:":
			free, err = strconv.ParseUint(fields[1], 10, 64)
		default:
			continue
		}
		if err != nil {
			return 0, 0, err
		}
		if total > 0 && free > 0 {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, err
	}
	return float64(total-min(total, free)) * 1024, float64(free) * 1024, nil
}
