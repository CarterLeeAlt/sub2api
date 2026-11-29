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
	options, err := parseCorrectionOptions(os.Args[1:], os.Stderr)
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

func parseCorrectionOptions(args []string, output io.Writer) (repository.OpenAIConsumptionCorrection, error) {
	options := repository.OpenAIConsumptionCorrection{}
	flags := flag.NewFlagSet("correct-openai-consumption", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.Int64Var(&options.AccountID, "account-id", 0, "OpenAI account ID")
	fromText := flags.String("from", "", "inclusive completion time (RFC3339)")
	throughText := flags.String("through", "", "exclusive completion time (RFC3339)")
	evidencePath := flags.String("evidence", "", "JSON array of source references and frozen historical commands; optional")
	flags.BoolVar(&options.Apply, "apply", false, "write verified official statistics; default only previews")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 {
		return options, fmt.Errorf("unexpected positional arguments: use named flags only")
	}
	if options.AccountID <= 0 {
		return options, fmt.Errorf("--account-id must be positive")
	}
	from, err := time.Parse(time.RFC3339Nano, *fromText)
	if err != nil {
		return options, fmt.Errorf("--from: %w", err)
	}
	through, err := time.Parse(time.RFC3339Nano, *throughText)
	if err != nil {
		return options, fmt.Errorf("--through: %w", err)
	}
	if from.IsZero() || from.Year() < 1 || !through.After(from) {
		return options, fmt.Errorf("--through must be after a nonzero --from")
	}
	options.From, options.Through = from, through
	if *evidencePath != "" {
		options.Evidence, err = repository.ReadOpenAIConsumptionEvidence(*evidencePath)
		if err != nil {
			return options, fmt.Errorf("historical evidence: %w", err)
		}
	}
	return options, nil
}

func run(parent context.Context, options repository.OpenAIConsumptionCorrection, output io.Writer) error {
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
	report, err := repository.CorrectOpenAIConsumption(ctx, db, options)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	return encoder.Encode(report)
}
