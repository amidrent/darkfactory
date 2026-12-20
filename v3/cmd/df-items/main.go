// Command df-items manages the hub's standalone work item tracker.
package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"flag"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"df3/internal/workitems"
)

func main() {
	os.Exit(run(workitems.ProductionConfig(), os.Args[1:], os.Stdout, os.Stderr))
}

func run(cfg workitems.Config, args []string, stdout, stderr io.Writer) int {
	var cmd command
	var reply []byte
	err := cmd.parse(args)
	if err == nil {
		reply, err = cfg.Execute(context.Background(), cmd.Request)
	} else if slices.Contains(args, "--json") {
		// A usage error may have stopped parsing before a trailing --json.
		cmd.json = true
	}
	code := 0
	if err != nil {
		reply, code = workitems.ErrorJSON(err)
		if !cmd.json {
			stdout = stderr
		}
	}
	// Machine replies (including nonzero SSH replies) are already complete
	// JSON values. Only reformat for interactive use.
	if !cmd.json {
		pretty := jsontext.Value(reply)
		_ = pretty.Indent()
		reply = append(pretty, '\n')
	}
	if _, err := stdout.Write(reply); err != nil && code == 0 {
		return 2
	}
	return code
}

type command struct {
	workitems.Request
	json bool
}

func usage(message string) error {
	return &workitems.Error{Code: "invalid_argument", Message: message, ExitCode: 2}
}

// Consume --json around positionals only. Once options begin, FlagSet must
// consume their values intact, even when a note or title is literally "--json".
func (c *command) positional(args []string) (string, []string) {
	for len(args) > 0 && args[0] == "--json" {
		c.json = true
		args = args[1:]
	}
	if len(args) == 0 {
		return "", nil
	}
	return args[0], args[1:]
}

func (c *command) parse(args []string) error {
	c.Command, args = c.positional(args)
	f := flag.NewFlagSet("df-items", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	if err := c.options(f); err != nil {
		return err
	}
	if c.Command != "add" && c.Command != "list" {
		var id string
		id, args = c.positional(args)
		if err := positive(&c.ID, id); err != nil {
			return usage("a positive item ID is required")
		}
	}
	if c.Command == "link" {
		var link string
		link, args = c.positional(args)
		c.Kind, c.Ref, _ = strings.Cut(link, ":")
	}
	f.BoolVar(&c.json, "json", c.json, "")
	if err := f.Parse(args); err != nil || f.NArg() != 0 {
		return usage("invalid flags or unexpected arguments for " + c.Command)
	}
	return nil
}

func positive(dst *int64, value string) error {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 1 || *dst != 0 {
		return errors.New("expected one positive decimal integer")
	}
	*dst = n
	return nil
}

// An explicitly empty value must not become an omitted key or filter.
func option(f *flag.FlagSet, name string, dst *string) {
	f.Func(name, "", func(value string) error {
		if value == "" || *dst != "" {
			return errors.New("expected one non-empty value")
		}
		*dst = value
		return nil
	})
}

func (c *command) options(f *flag.FlagSet) error {
	switch c.Command {
	case "show":
		return nil
	case "list":
		option(f, "project", &c.Project)
		option(f, "status", &c.Status)
		f.BoolVar(&c.DueWaiting, "due-waiting", false, "")
		return nil
	}
	option(f, "idempotency-key", &c.IdempotencyKey)
	switch c.Command {
	case "add":
		option(f, "project", &c.Project)
		option(f, "title", &c.Title)
		option(f, "done-means", &c.DoneMeans)
	case "comment":
		option(f, "text", &c.Text)
	default:
		return c.guardedOptions(f)
	}
	return nil
}

func (c *command) guardedOptions(f *flag.FlagSet) error {
	f.Func("expected-version", "", func(value string) error {
		return positive(&c.ExpectedVersion, value)
	})
	switch c.Command {
	case "link", "ack-checkback":
		// No additional options.
	case "set":
		option(f, "status", &c.Status)
		option(f, "note", &c.Note)
		option(f, "wake-ref", &c.WakeRef)
	case "reopen":
		option(f, "reason", &c.Reason)
	case "done":
		f.BoolVar(&c.Force, "force", false, "")
		option(f, "reason", &c.Reason)
	default:
		return usage("expected add, list, show, link, comment, set, ack-checkback, reopen or done")
	}
	return nil
}
