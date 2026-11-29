package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/bec-project/bec_log_ingestor/internal/config"
	"github.com/bec-project/bec_log_ingestor/internal/ingest"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	flags := flag.NewFlagSet("bec_log_ingestor", flag.ContinueOnError)
	var path, metricsPath *string
	var version bool
	fileValue := func(target **string) func(string) error {
		return func(value string) error {
			if *target != nil {
				return errors.New("file argument specified more than once")
			}
			*target = &value
			return nil
		}
	}
	flags.Func("c", "Specify a config file", fileValue(&path))
	flags.Func("config", "Specify a config file", fileValue(&path))
	flags.Func("m", "Specify a metrics interval config file", fileValue(&metricsPath))
	flags.Func("metrics_config", "Specify a metrics interval config file", fileValue(&metricsPath))
	flags.BoolVar(&version, "version", false, "Print version")
	flags.BoolVar(&version, "V", false, "Print version")
	if err := flags.Parse(shortOptions(args)); err == flag.ErrHelp {
		return 0
	} else if err != nil {
		return 2
	}
	if version {
		fmt.Println("bec_log_ingestor", ingest.Version)
		return 0
	}
	if path == nil || flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	override := ""
	if metricsPath != nil {
		override = *metricsPath
	}
	cfg, err := config.Load(*path, override, os.Stdout)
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

// clap also accepts a value attached directly to a short file option.
func shortOptions(args []string) []string {
	result := slices.Clone(args)
	for i := 0; i < len(result); i++ {
		arg := result[i]
		switch arg {
		case "--":
			return result
		case "-c", "-m", "--config", "--metrics_config":
			i++
		default:
			if len(arg) > 2 && arg[0] == '-' && (arg[1] == 'c' || arg[1] == 'm') && arg[2] != '=' {
				result[i] = arg[:2] + "=" + arg[2:]
			}
		}
	}
	return result
}
