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
	last  time.Time
	total uint64
	work  [4]uint64
	usage float64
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
	var counters [10]uint64
	for i, field := range fields[1:min(len(fields), len(counters)+1)] {
		counters[i], err = strconv.ParseUint(field, 10, 64)
		if err != nil {
			return 0, err
		}
	}
	// Linux already includes guest in user and guest_nice in nice.
	user := counters[0] - min(counters[0], counters[8])
	nice := counters[1] - min(counters[1], counters[9])
	system := counters[2] + counters[5] + counters[6]
	guest := counters[8] + counters[9]
	work := [4]uint64{nice, user, system, counters[7] + guest}
	total := user + nice + system + guest + counters[3] + counters[4] + counters[7]
	elapsed := float32(max(1, total-min(total, s.total)))
	var busy float32
	for i, current := range work {
		busy += float32(current-min(current, s.work[i])) / elapsed
	}
	s.usage = float64(min(100, busy*100))
	s.total, s.work, s.last = total, work, now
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
