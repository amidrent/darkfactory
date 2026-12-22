package main

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/release"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const bookVerifyUsage = `dfc book verify --book DB [--legacy] [--receipt PATH | --pin-receipt PATH] [--arbitration] [--json]
  Default: read-only, with no receipt or lock file created.
  --legacy       Verify a complete pre-projection Book (format 0) offline
  --receipt      Check an existing regular 0600 receipt outside the Book directory
  --pin-receipt  Verify and atomically advance a current Book receipt and its .lock
                 in a separate private 0700 directory (not with --legacy)
  --arbitration  Include redacted third-family arbitration evidence on success
                 (an empty matrix is not a Book verification failure)
  --json         Emit the redacted verification result or failure code`

type bookVerifyFlags struct {
	book, receipt, pinReceipt   string
	asJSON, legacy, arbitration bool
}

func bookOption(arg string) (name, value string, hasValue bool) {
	arg, ok := strings.CutPrefix(arg, "-")
	if !ok {
		return "", "", false
	}
	return strings.Cut(strings.TrimPrefix(arg, "-"), "=")
}

func parseBookVerifyArgs(args []string) (bookVerifyFlags, error) {
	var out bookVerifyFlags
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		name, value, hasValue := bookOption(args[i])
		if name == "" || seen[name] {
			return out, fault.New("BOOK_FLAGS", "Use each dfc book verify option at most once")
		}
		seen[name] = true
		switch name {
		case "book", "receipt", "pin-receipt":
			if !hasValue {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return out, fault.New("BOOK_FLAGS", "Supply a path after --"+name)
				}
				i++
				value = args[i]
			}
			if strings.TrimSpace(value) == "" {
				return out, fault.New("BOOK_FLAGS", "Supply a nonempty path after --"+name)
			}
			switch name {
			case "book":
				out.book = value
			case "receipt":
				out.receipt = value
			case "pin-receipt":
				out.pinReceipt = value
			}
		case "json", "legacy", "arbitration":
			v := true
			if hasValue {
				parsed, err := strconv.ParseBool(value)
				if err != nil {
					return out, fault.New("BOOK_FLAGS", "Use a boolean value for --"+name)
				}
				v = parsed
			}
			switch name {
			case "json":
				out.asJSON = v
			case "legacy":
				out.legacy = v
			case "arbitration":
				out.arbitration = v
			}
		default:
			return out, fault.New("BOOK_FLAGS", "Use dfc book verify --help")
		}
	}
	if out.pinReceipt != "" && (out.legacy || out.receipt != "") {
		return out, fault.New("BOOK_FLAGS", "Do not combine --pin-receipt with --receipt or --legacy")
	}
	if out.book == "" {
		return out, fault.New("BOOK_REQUIRED", "Supply --book pointing to the private Book database")
	}
	return out, nil
}

func rawArgsRequestJSON(args []string) bool {
	for _, arg := range args {
		name, value, hasValue := bookOption(arg)
		if name == "json" {
			if parsed, err := strconv.ParseBool(value); !hasValue || err != nil || parsed {
				return true
			}
		}
	}
	return false
}

func bookVerifyCode(err error) (string, bool, bool) {
	switch {
	case errors.Is(err, book.ErrBookSchema):
		return "BOOK_SCHEMA", false, true
	case errors.Is(err, book.ErrBookChain):
		return "BOOK_CHAIN", false, true
	case errors.Is(err, book.ErrBookStateMismatch):
		return "BOOK_STATE_MISMATCH", false, true
	case errors.Is(err, book.ErrBookReduce):
		return "BOOK_REDUCE", false, true
	case errors.Is(err, book.ErrBookProof):
		return "BOOK_PROOF", false, true
	case errors.Is(err, book.ErrBookBusy):
		return "BOOK_BUSY", true, true
	case errors.Is(err, context.DeadlineExceeded):
		return "TIMEOUT", true, true
	case errors.Is(err, context.Canceled):
		return "CANCELLED", false, true
	default:
		return "", false, false
	}
}

func bookVerifyDetail(code string) string {
	switch code {
	case "BOOK_COMMAND", "BOOK_FLAGS", "BOOK_REQUIRED":
		return "Use dfc book --help for required paths and options"
	case "BOOK_ALREADY_MIGRATED":
		return "The Book already contains an immutable migration receipt"
	case "BOOK_MIGRATION_DIFF":
		return "The migration failed verification, durable equality or proof checks"
	case "BOOK_MIGRATION_INCOMPLETE":
		return "Keep writers fenced and inspect the private journal before dfc book rollback"
	case "BOOK_MIGRATION_UNSAFE", "BOOK_MIGRATION_FAILED", "BOOK_MIGRATION_SPACE":
		return "Check private paths, free space and closed database generations before migration"
	case "BOOK_SCHEMA":
		return "The Book schema, version or container is unsupported or damaged"
	case "BOOK_CHAIN":
		return "The Book event chain or verified head receipt failed continuity"
	case "BOOK_STATE_MISMATCH":
		return "The Book current projection does not match full replay"
	case "BOOK_REDUCE":
		return "A Book event patch cannot be reduced during full replay"
	case "BOOK_PROOF":
		return "A Book proof failed release.Green verification"
	case "BOOK_BUSY":
		return "The Book is busy or fenced for maintenance; retry read-only verification"
	case "CANCELLED":
		return "Verification was cancelled"
	case "TIMEOUT":
		return "Verification timed out; retry read-only verification"
	default:
		return "The Book could not be verified"
	}
}

func bookVerifyFailure(out io.Writer, asJSON bool, code string, retryable bool) error {
	if asJSON {
		_ = json.NewEncoder(out).Encode(struct {
			OK        bool   `json:"ok"`
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		}{false, code, retryable})
	}
	return fault.New(code, bookVerifyDetail(code))
}

func checkBookProofs(state book.State) error {
	for _, proof := range state.Proofs {
		if !release.Green(state, proof) {
			return book.ErrBookProof
		}
	}
	return nil
}

func runBook(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 0 && (args[0] == "migrate" || args[0] == "rollback") {
		return runBookMigration(ctx, args, out)
	}
	if len(args) == 1 || len(args) == 2 && args[0] == "verify" {
		if last := args[len(args)-1]; last == "-h" || last == "--help" {
			usage := bookVerifyUsage
			if len(args) == 1 {
				usage += "\n" + bookMigrationUsage
			}
			_, err := fmt.Fprintln(out, usage)
			return err
		}
	}
	if len(args) == 0 || args[0] != "verify" {
		return bookVerifyFailure(out, rawArgsRequestJSON(args), "BOOK_COMMAND", false)
	}
	flags, err := parseBookVerifyArgs(args[1:])
	if err != nil {
		code := "BOOK_FLAGS"
		var f *fault.Fault
		if errors.As(err, &f) {
			code = f.Code
		}
		return bookVerifyFailure(out, rawArgsRequestJSON(args[1:]), code, false)
	}
	var res book.VerifyResult
	switch {
	case flags.pinReceipt != "":
		res, err = book.VerifyAndPin(ctx, flags.book, flags.pinReceipt, checkBookProofs)
	case flags.receipt != "":
		res, err = book.VerifyWithReceipt(ctx, flags.book, flags.receipt, flags.legacy)
	case flags.legacy:
		res, err = book.VerifyLegacyContext(ctx, flags.book)
	default:
		res, err = book.VerifyContext(ctx, flags.book)
	}
	if err == nil && flags.pinReceipt == "" {
		err = checkBookProofs(res.State)
	}
	if err != nil {
		code, retryable, known := bookVerifyCode(err)
		if !known {
			code = "BOOK_SCHEMA"
		}
		return bookVerifyFailure(out, flags.asJSON, code, retryable)
	}
	res.GreenProofs = res.Proofs
	var matrix []release.ArbitrationProof
	if flags.arbitration {
		matrix = release.ArbitrationEvidence(res.State)
	}
	if flags.asJSON {
		return json.NewEncoder(out).Encode(struct {
			book.VerifyResult
			Arbitration []release.ArbitrationProof `json:"arbitration,omitzero"`
		}{res, matrix})
	}
	_, err = fmt.Fprintf(out, "ok=true format=%d seq=%d head_sha256=%s state_sha256=%s proofs=%d green_proofs=%d\n",
		res.Format, res.Seq, res.HeadSHA256, res.StateSHA256, res.Proofs, res.GreenProofs)
	if err != nil || !flags.arbitration {
		return err
	}
	if _, err := fmt.Fprint(out, "arbitration="); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(matrix)
}
