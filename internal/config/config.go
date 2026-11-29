package config

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"time"

	"github.com/pelletier/go-toml/v2"
)

var ErrInvalid = errors.New("invalid configuration")

type Interval map[string]uint64

func (i Interval) Duration() (time.Duration, error) {
	units := map[string]time.Duration{
		"Millis": time.Millisecond, "Secondly": time.Second, "Minutely": time.Minute,
		"Hourly": time.Hour, "Daily": 24 * time.Hour, "Weekly": 7 * 24 * time.Hour,
	}
	for unit, count := range i {
		scale := units[unit]
		if len(i) == 1 && scale > 0 && count > 0 && count <= uint64(math.MaxInt64/int64(scale)) {
			return time.Duration(count) * scale, nil
		}
	}
	return 0, fmt.Errorf("invalid interval %v", i)
}

type Auth struct {
	Username *string
	Password *string
}

type Config struct {
	Redis struct {
		URL struct {
			URL  *string
			Port *uint16
		}
		ChunkSize   uint16 `toml:"chunk_size"`
		BlockMillis uint64 `toml:"blocktime_millis"`
		Group       string `toml:"consumer_group"`
		Consumer    string `toml:"consumer_id"`
	}
	Loki struct {
		URL       *string
		Auth      Auth
		ChunkSize uint16   `toml:"chunk_size"`
		Beamline  string   `toml:"beamline_name"`
		Push      Interval `toml:"push_interval"`
	}
	Metrics struct {
		URL       *string
		Auth      Auth
		UserPath  string `toml:"user_config_path"`
		Intervals map[string]Interval
		Dynamic   map[string]Dynamic
		Watchdog  Interval `toml:"watchdog_interval"`
		Publish   Interval `toml:"publish_interval"`
	}
	Logging        bool   `toml:"enable_logging"`
	CollectMetrics bool   `toml:"enable_metrics"`
	Hostname       string `toml:"-"`
}

type Dynamic struct {
	Key      *string
	ReadType any           `toml:"read_type"`
	Poll     time.Duration `toml:"-"`
}

func (c Config) RedisURL() string {
	return fmt.Sprintf("%s:%d", *c.Redis.URL.URL, *c.Redis.URL.Port)
}

func Load(path, override string, diagnostics io.Writer) (Config, error) {
	var c Config
	c.Logging, c.CollectMetrics = true, true
	c.Redis.ChunkSize, c.Redis.BlockMillis = 100, 1000
	c.Redis.Group, c.Redis.Consumer = "log-ingestor", "log-ingestor"
	c.Loki.ChunkSize, c.Loki.Beamline = 100, "x99xa"
	if err := read(path, &c); err != nil {
		return c, err
	}
	if c.Redis.URL.URL == nil || c.Redis.URL.Port == nil || c.Loki.URL == nil || c.Metrics.URL == nil ||
		c.Loki.Auth.Username == nil || c.Loki.Auth.Password == nil || c.Metrics.Auth.Username == nil || c.Metrics.Auth.Password == nil {
		return c, fmt.Errorf("%w: requires redis.url, loki and metrics connection fields", ErrInvalid)
	}
	if c.Loki.Push == nil {
		c.Loki.Push = Interval{"Secondly": 3}
	}
	if c.Metrics.Watchdog == nil {
		c.Metrics.Watchdog = Interval{"Secondly": 60}
	}
	if c.Metrics.Publish == nil {
		c.Metrics.Publish = Interval{"Secondly": 1}
	}
	if c.Metrics.Intervals == nil {
		c.Metrics.Intervals = make(map[string]Interval)
	}
	for _, filename := range []string{c.Metrics.UserPath, override} {
		if filename == "" {
			continue
		}
		var extra struct{ Intervals map[string]Interval }
		if err := read(filename, &extra); err != nil {
			if filename == c.Metrics.UserPath && filename != override && os.IsNotExist(err) {
				fmt.Fprintf(diagnostics, "ERROR: Metric intervals config file not found at %q\n", filename)
				continue
			}
			return c, err
		}
		maps.Copy(c.Metrics.Intervals, extra.Intervals)
	}
	for _, interval := range []Interval{c.Loki.Push, c.Metrics.Watchdog, c.Metrics.Publish} {
		if _, err := interval.Duration(); err != nil {
			return c, err
		}
	}
	for key, interval := range c.Metrics.Intervals {
		if _, err := interval.Duration(); err != nil {
			return c, fmt.Errorf("metric %q: %w", key, err)
		}
	}
	if c.Loki.ChunkSize == 0 || c.Redis.BlockMillis > uint64(math.MaxInt64/int64(time.Millisecond)) {
		return c, fmt.Errorf("invalid chunk size or blocking timeout")
	}
	for name, dynamic := range c.Metrics.Dynamic {
		if err := dynamic.parse(); err != nil {
			return c, fmt.Errorf("dynamic metric %q: %w", name, err)
		}
		c.Metrics.Dynamic[name] = dynamic
	}
	c.Hostname, _ = os.Hostname()
	if c.Hostname == "" {
		c.Hostname = "failed_to_parse_hostname"
	}
	return c, nil
}

func (d *Dynamic) parse() error {
	if d.Key == nil {
		return fmt.Errorf("key is required")
	}
	if d.ReadType == "PubSub" {
		return nil
	}
	table, ok := d.ReadType.(map[string]any)
	if ok && len(table) == 1 {
		if poll, ok := table["Poll"].(map[string]any); ok && len(poll) == 1 {
			for unit, value := range poll {
				if count, ok := value.(int64); ok && count > 0 {
					duration, err := (Interval{unit: uint64(count)}).Duration()
					d.Poll = duration
					return err
				}
			}
		}
	}
	return fmt.Errorf("invalid read_type")
}

func read(path string, dest any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if toml.Unmarshal(data, dest) != nil {
		return fmt.Errorf("%w: invalid TOML in %q", ErrInvalid, path)
	}
	return nil
}
