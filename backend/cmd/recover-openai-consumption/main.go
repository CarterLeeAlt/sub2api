package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	_ "github.com/lib/pq"
)

func main() {
	options, err := parseRecoveryOptions(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, options, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func parseRecoveryOptions(args []string, output io.Writer) (repository.OpenAIConsumptionLegacyRecovery, error) {
	options := repository.OpenAIConsumptionLegacyRecovery{}
	flags := flag.NewFlagSet("recover-openai-consumption", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.Int64Var(&options.AccountID, "account-id", 0, "account whose legacy calls will be previewed")
	before := flags.String("legacy-before", "", "exclusive verified legacy cutoff (RFC3339); never inferred from local startup")
	flags.BoolVar(&options.Apply, "apply", false, "apply the previewed rules; default is read-only")
	flags.BoolVar(&options.AllLegacyOwnersStopped, "confirm-all-legacy-owners-stopped", false, "confirm every old instance/replica able to own these calls has exited")
	flags.StringVar(&options.Evidence, "evidence", "", "reference to verified shutdown/deployment evidence; required for apply")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 {
		return options, fmt.Errorf("unexpected positional arguments")
	}
	at, err := time.Parse(time.RFC3339Nano, *before)
	if err != nil {
		return options, fmt.Errorf("--legacy-before: %w", err)
	}
	options.Through = at
	return options, options.Validate()
}

func run(parent context.Context, options repository.OpenAIConsumptionLegacyRecovery, output io.Writer) error {
	if err := options.Validate(); err != nil {
		return err
	}
	cfg, err := config.LoadForBootstrap()
	if err != nil {
		return err
	}
	db, err := sql.Open("postgres", cfg.Database.DSN())
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	report, err := repository.RecoverLegacyOpenAIConsumption(ctx, db, options)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	return encoder.Encode(report)
}
