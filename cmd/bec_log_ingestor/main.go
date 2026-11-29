package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/bec-project/bec_log_ingestor/internal/config"
	"github.com/bec-project/bec_log_ingestor/internal/ingest"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	flags := flag.NewFlagSet("bec_log_ingestor", flag.ContinueOnError)
	var path, metricsPath string
	var version bool
	flags.StringVar(&path, "c", "", "Specify a config file")
	flags.StringVar(&path, "config", "", "Specify a config file")
	flags.StringVar(&metricsPath, "m", "", "Specify a metrics interval config file")
	flags.StringVar(&metricsPath, "metrics_config", "", "Specify a metrics interval config file")
	flags.BoolVar(&version, "version", false, "Print version")
	flags.BoolVar(&version, "V", false, "Print version")
	if err := flags.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil {
		return 2
	}
	if version {
		fmt.Println("bec_log_ingestor", ingest.Version)
		return 0
	}
	if path == "" || flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	cfg, err := config.Load(path, metricsPath, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, config.ErrInvalid) {
			return 101
		}
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := ingest.Run(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 69
	}
	return 0
}
