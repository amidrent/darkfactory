package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"df3/internal/book"
	"df3/internal/scheduler"
	"df3/internal/scorecard"
	"df3/internal/telemetry"
)

const bookMigrationUsage = `dfc book migrate --book DB --telemetry DB --backup-dir DIR (--dry-run | --write) [--json]
  Stop all users first. Use a private backup directory on independent storage.
  --dry-run  Verify and classify without creating or changing any files
  --write    Back up, restore-test, compact, verify and enable the closed pair
dfc book rollback --book DB [--json]
  Recover an incomplete swap or restore the unchanged pre-admission generation only.`

// Keep dependencies on release.Green (via checkBookProofs) and the scheduler
// above book. Use the same cut for both reports, not the new receipt time.
func migrationEquality(before, after book.State) error {
	if checkBookProofs(before) != nil || checkBookProofs(after) != nil || !reflect.DeepEqual(before.Proofs, after.Proofs) {
		return book.ErrMigrationDiff
	}
	for _, w := range []scorecard.Window{scorecard.Window24h, scorecard.Window7d, scorecard.Window30d, scorecard.WindowAll} {
		want, err := scorecard.Compute(before, w, before.Last)
		if err != nil {
			return book.ErrMigrationDiff
		}
		got, err := scorecard.Compute(after, w, before.Last)
		if err != nil || !reflect.DeepEqual(got, want) {
			return book.ErrMigrationDiff
		}
	}
	return nil
}

func migrationArgs(args []string) (book.MigrationOptions, string) {
	var o book.MigrationOptions
	rollback := args[0] == "rollback"
	seen := map[string]bool{}
	for i := 1; i < len(args); i++ {
		name, value, set := bookOption(args[i])
		if seen[name] || rollback && name != "book" && name != "json" {
			return o, "BOOK_FLAGS"
		}
		seen[name] = true
		switch name {
		case "book", "telemetry", "backup-dir":
			if !set {
				i++
				if i >= len(args) || strings.HasPrefix(args[i], "-") {
					return o, "BOOK_FLAGS"
				}
				value = args[i]
			}
			if strings.TrimSpace(value) == "" {
				return o, "BOOK_FLAGS"
			}
			switch name {
			case "book":
				o.Book = value
			case "telemetry":
				o.Telemetry = value
			case "backup-dir":
				o.BackupDir = value
			}
		case "dry-run", "write", "json":
			if set {
				return o, "BOOK_FLAGS"
			}
		default:
			return o, "BOOK_FLAGS"
		}
	}
	o.DryRun, o.Write = seen["dry-run"], seen["write"]
	if len(seen) == 0 || len(seen) == 1 && seen["json"] {
		return o, "BOOK_COMMAND"
	}
	if o.Book == "" || !rollback && (o.Telemetry == "" || o.BackupDir == "" || o.DryRun == o.Write) {
		return o, "BOOK_FLAGS"
	}
	o.DecisionSHA256 = scheduler.DecisionSHA256
	o.CheckEquality = migrationEquality
	o.OpenStore = func(path, generation string, asOf time.Time) (book.MigrationStore, error) {
		return telemetry.OpenStoreWithOptions(path, telemetry.StoreOptions{Generation: generation, Now: func() time.Time { return asOf }})
	}
	return o, ""
}

func runBookMigration(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
		_, err := fmt.Fprintln(out, bookMigrationUsage)
		return err
	}
	asJSON := rawArgsRequestJSON(args)
	o, code := migrationArgs(args)
	if code != "" {
		return bookVerifyFailure(out, asJSON, code, false)
	}
	var result book.MigrationResult
	var err error
	if args[0] == "rollback" {
		err = book.RollbackMigration(ctx, o.Book)
		if err == nil {
			if asJSON {
				_, err = fmt.Fprintln(out, `{"ok":true,"rolled_back":true}`)
			} else {
				_, err = fmt.Fprintln(out, "ok=true rolled_back=true")
			}
			return err
		}
	} else {
		result, err = book.Migrate(ctx, o)
	}
	if err != nil {
		for _, sentinel := range []error{book.ErrMigrationIncomplete, book.ErrAlreadyMigrated, book.ErrMigrationDiff, book.ErrMigrationSpace, book.ErrMigrationUnsafe, telemetry.ErrFull, telemetry.ErrInvalid} {
			if errors.Is(err, sentinel) {
				return bookVerifyFailure(out, asJSON, sentinel.Error(), false)
			}
		}
		if errors.Is(err, book.ErrMaintenance) || errors.Is(err, telemetry.ErrBusy) {
			err = book.ErrBookBusy
		}
		code, retry, known := bookVerifyCode(err)
		if !known {
			code = "BOOK_MIGRATION_FAILED"
		}
		return bookVerifyFailure(out, asJSON, code, retry)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(result)
	}
	_, err = fmt.Fprintf(out, "ok=true dry_run=%t quiescent=%t source_seq=%d source_head_sha256=%s kept_rows=%d dropped_telemetry_rows=%d split_members=%d new_seq=%d projected_bytes=%d green_proofs=%d/%d\nmembers=%v eligible_observations=%v equality=%s\n",
		result.DryRun, result.Quiescent, result.SourceSeq, result.SourceHeadSHA256, result.KeptRows, result.DroppedTelemetryRows, result.SplitMembers,
		result.NewSeq, result.ProjectedBytes, result.GreenProofs, result.Proofs, result.Members, result.Eligible, strings.Join(result.Equality, ","))
	return err
}
