package config

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExampleAndOverride(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	c, err := Load("install/example_config.toml", "install/example_metrics_config.toml", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]time.Duration{"cpu_usage_percent": 30 * time.Second, "ram_usage_bytes": 15 * time.Second, "new_metric": 53 * time.Second} {
		if got, err := c.Metrics.Intervals[name].Duration(); err != nil || got != want {
			t.Errorf("%s = %s (%v), want %s", name, got, err, want)
		}
	}
	if c.Metrics.Dynamic["dynamic_metric"].Poll != 15*time.Second || c.Metrics.Dynamic["dynamic_metric_2"].Poll != 0 {
		t.Fatal("unexpected dynamic read mode")
	}
}

func TestMissingFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-fields.toml")
	if err := os.WriteFile(path, []byte("enable_logging = false\nenable_metrics = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, "", io.Discard); err == nil {
		t.Fatal("accepted missing connection fields")
	}
}
