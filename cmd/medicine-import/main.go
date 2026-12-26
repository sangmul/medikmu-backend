// Command medicine-import loads patient-facing medicine text from a licensed or pharmacist-reviewed source (#121).
//
//	medicine-import import -file text.json     upsert as pending (never visible to patients)
//	medicine-import pending                    list codes waiting for review
//	medicine-import approve -reviewer "Name" -code CODE | -all
//
// The file is a JSON array of records (see domain.InfoImport). Importing a code again resets it to pending. Uses DATABASE_URL.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/medicines/domain"
	"github.com/sangmul/medikmu-backend/internal/medicines/store"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
)

const usage = "usage: medicine-import import -file FILE | pending | approve -reviewer NAME (-code CODE | -all)"

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	return dispatch(ctx, store.New(pool), args, out)
}

func dispatch(ctx context.Context, imp domain.Importer, args []string, out io.Writer) error {
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "import":
		file := fs.String("file", "", "JSON file")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Clean(*file)) // #nosec G304 G703 -- an operator tool: the path is the operator's own argument
		if err != nil {
			return fmt.Errorf("read file: %w", err)
		}
		items, err := Parse(raw)
		if err != nil {
			return err
		}
		if err := imp.Import(ctx, items); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "imported %d medicines as pending; review them, then run approve\n", len(items))
	case "pending":
		codes, err := imp.Pending(ctx)
		if err != nil {
			return err
		}
		for _, c := range codes {
			_, _ = fmt.Fprintln(out, c)
		}
	case "approve":
		reviewer := fs.String("reviewer", "", "name of the reviewing pharmacist")
		code := fs.String("code", "", "one medicine code")
		all := fs.Bool("all", false, "approve every pending code")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if strings.TrimSpace(*reviewer) == "" || (*code == "") == !*all {
			return errors.New("approve needs -reviewer and exactly one of -code or -all")
		}
		codes := []string{*code}
		if *all {
			var err error
			if codes, err = imp.Pending(ctx); err != nil {
				return err
			}
		}
		for _, c := range codes {
			if err := imp.Approve(ctx, c, strings.TrimSpace(*reviewer)); err != nil {
				return fmt.Errorf("approve %s: %w", c, err)
			}
		}
		_, _ = fmt.Fprintf(out, "approved %d medicines\n", len(codes))
	default:
		return errors.New(usage)
	}
	return nil
}

// Parse decodes and validates an import file. Unknown fields are rejected so dosing tables or other free-form data
// cannot slip in, and one bad record rejects the whole file.
func Parse(raw []byte) ([]domain.InfoImport, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var items []domain.InfoImport
	if err := dec.Decode(&items); err != nil {
		return nil, fmt.Errorf("parse file: %w", err)
	}
	if len(items) == 0 {
		return nil, errors.New("file has no records")
	}
	seen := map[string]bool{}
	var problems []string
	for n, it := range items {
		for k, v := range it.Validate() {
			problems = append(problems, fmt.Sprintf("record %d (%s) %s: %s", n+1, it.Code, k, v))
		}
		if seen[it.Code] {
			problems = append(problems, fmt.Sprintf("record %d: duplicate code %s", n+1, it.Code))
		}
		seen[it.Code] = true
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("invalid file:\n  %s", strings.Join(problems, "\n  "))
	}
	return items, nil
}
