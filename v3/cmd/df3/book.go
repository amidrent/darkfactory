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

type bookVerifyFlags struct {
	book   string
	asJSON bool
	legacy bool
}

func parseBookVerifyArgs(args []string) (bookVerifyFlags, error) {
	var out bookVerifyFlags
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "" || !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" {
			return out, fault.New("BOOK_FLAGS", "Use dfc book verify --book DB [--legacy] [--json]")
		}
		name := strings.TrimLeft(arg, "-")
		value := ""
		hasValue := false
		if n, v, ok := strings.Cut(name, "="); ok {
			name, value, hasValue = n, v, true
		}
		if name == "" || seen[name] {
			return out, fault.New("BOOK_FLAGS", "Use each dfc book verify option at most once")
		}
		seen[name] = true
		switch name {
		case "book":
			if !hasValue {
				if i+1 >= len(args) {
					return out, fault.New("BOOK_FLAGS", "Supply a path after --book")
				}
				i++
				value = args[i]
			}
			if strings.TrimSpace(value) == "" {
				return out, fault.New("BOOK_FLAGS", "Supply a nonempty path after --book")
			}
			out.book = value
		case "json", "legacy":
			v := true
			if hasValue {
				parsed, err := strconv.ParseBool(value)
				if err != nil {
					return out, fault.New("BOOK_FLAGS", "Use --json or --legacy without an invalid value")
				}
				v = parsed
			}
			if name == "json" {
				out.asJSON = v
			} else {
				out.legacy = v
			}
		default:
			return out, fault.New("BOOK_FLAGS", "Use dfc book verify --book DB [--legacy] [--json]")
		}
	}
	if strings.TrimSpace(out.book) == "" {
		return out, fault.New("BOOK_REQUIRED", "Supply --book pointing to the private Book database")
	}
	return out, nil
}

func rawArgsRequestJSON(args []string) bool {
	for _, arg := range args {
		name := strings.TrimLeft(arg, "-")
		if name == "json" {
			return true
		}
		if n, v, ok := strings.Cut(name, "="); ok && n == "json" {
			if parsed, err := strconv.ParseBool(v); err == nil {
				return parsed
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

func runBook(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fault.New("BOOK_COMMAND", "Use dfc book verify --book DB [--legacy] [--json]")
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(out, `dfc book verify --book DB [--legacy] [--json]
  --legacy  Explicit offline verification of a complete pre-projection Book (format 0)
  --json    Emit the redacted verification result or failure code`)
		return nil
	}
	if args[0] != "verify" {
		return fault.New("BOOK_COMMAND", "Use dfc book verify --book DB [--legacy] [--json]")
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
	if flags.legacy {
		res, err = book.VerifyLegacyContext(ctx, flags.book)
	} else {
		res, err = book.VerifyContext(ctx, flags.book)
	}
	if err != nil {
		code, retryable, known := bookVerifyCode(err)
		if !known {
			if ctx.Err() != nil {
				code, retryable = "CANCELLED", false
			} else {
				code = "BOOK_SCHEMA"
			}
		}
		return bookVerifyFailure(out, flags.asJSON, code, retryable)
	}
	green := 0
	for _, id := range res.ProofIDs {
		if !release.Green(res.State, res.State.Proofs[id]) {
			return bookVerifyFailure(out, flags.asJSON, "BOOK_PROOF", false)
		}
		green++
	}
	res.GreenProofs = green
	if err := book.PinVerifiedHead(flags.book, res); err != nil {
		code, retryable, known := bookVerifyCode(err)
		if !known {
			code = "BOOK_CHAIN"
		}
		return bookVerifyFailure(out, flags.asJSON, code, retryable)
	}
	if flags.asJSON {
		return json.NewEncoder(out).Encode(res)
	}
	_, err = fmt.Fprintf(out, "ok=true format=%d seq=%d head_sha256=%s state_sha256=%s proofs=%d green_proofs=%d\n",
		res.Format, res.Seq, res.HeadSHA256, res.StateSHA256, res.Proofs, res.GreenProofs)
	return err
}
