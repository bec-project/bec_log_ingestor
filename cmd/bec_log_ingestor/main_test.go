package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCommandExitStatus(t *testing.T) {
	root := t.TempDir()
	invalid := filepath.Join(root, "invalid.toml")
	if err := os.WriteFile(invalid, []byte("["), 0600); err != nil {
		t.Fatal(err)
	}
	disabled := filepath.Join(root, "disabled.toml")
	input := `enable_logging = false
enable_metrics = false
[redis.url]
url = "redis://127.0.0.1"
port = 0
[loki]
url = ""
auth = { username = "", password = "" }
[metrics]
url = ""
auth = { username = "", password = "" }
`
	if err := os.WriteFile(disabled, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"help", []string{"--help"}, 0},
		{"version", []string{"-V"}, 0},
		{"required config", nil, 2},
		{"missing config", []string{"-c", filepath.Join(root, "missing.toml")}, 1},
		{"invalid config", []string{"-c", invalid}, 101},
		{"disabled services", []string{"--config", disabled}, 69},
		{"attached short option", []string{"-c" + disabled}, 69},
		{"duplicate config", []string{"-c", disabled, "--config", disabled}, 2},
		{"missing metrics file", []string{"-c", disabled, "--metrics_config", filepath.Join(root, "missing.toml")}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := run(tc.args); got != tc.code {
				t.Fatalf("exit %d, want %d", got, tc.code)
			}
		})
	}
}
