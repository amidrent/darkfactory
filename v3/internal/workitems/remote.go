package workitems

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"time"
)

// Config provides Go-only fixtures for the clock, host layout and external
// commands. Run, like exec.CommandContext(...).Output, must honor cancellation.
type Config struct {
	Hostname   string
	HomeDir    string
	Now        func() time.Time
	Run        func(context.Context, string, ...string) ([]byte, error)
	SSHTimeout time.Duration
}

// ProductionConfig does not accept routing or storage overrides from the CLI
// environment. In particular, the worker has no need to resolve a local home.
func ProductionConfig() Config {
	host, err := os.Hostname()
	if err != nil {
		return Config{}
	}
	c := Config{Hostname: host}
	if host == "cloud-hub" {
		if u, err := user.LookupId(strconv.Itoa(os.Geteuid())); err == nil {
			c.HomeDir = u.HomeDir
		}
	}
	return c
}

// Request is the parsed command, independent of flag order, --json placement
// and transport. Status is a comma-separated filter for list. The key is not
// part of the payload hashed for replay or recorded in an item's audit trail.
type Request struct {
	Command         string `json:"command"`
	ID              int64  `json:"id,omitzero"`
	ExpectedVersion int64  `json:"expected_version,omitzero"`
	Project         string `json:"project,omitzero"`
	Title           string `json:"title,omitzero"`
	DoneMeans       string `json:"done_means,omitzero"`
	Status          string `json:"status,omitzero"`
	DueWaiting      bool   `json:"due_waiting,omitzero"`
	Kind            string `json:"kind,omitzero"`
	Ref             string `json:"ref,omitzero"`
	Note            string `json:"note,omitzero"`
	WakeRef         string `json:"wake_ref,omitzero"`
	Text            string `json:"text,omitzero"`
	Force           bool   `json:"force,omitzero"`
	Reason          string `json:"reason,omitzero"`
	IdempotencyKey  string `json:"-"`
}

// Error is the machine-readable failure shared by the hub and client.
type Error struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	ExitCode int    `json:"exit_code"`
	wire     []byte
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func invalid(message string) *Error {
	return &Error{Code: "invalid_argument", Message: message, ExitCode: 2}
}

// ErrorJSON returns the complete error envelope and process exit status. Do
// not re-encode a hub error: callers must see the original reply even on SSH.
func ErrorJSON(err error) ([]byte, int) {
	var e *Error
	if !errors.As(err, &e) {
		e = &Error{Code: "storage_error", Message: "work item operation failed", ExitCode: 2}
	}
	if e.wire != nil {
		return e.wire, e.ExitCode
	}
	out, _ := json.Marshal(struct {
		Error *Error `json:"error"`
	}{e})
	return out, e.ExitCode
}

// Execute returns one JSON value on success. Only the hub path can initialize
// SQLite; neither validation nor SSH failure ever falls back to local storage.
func (c Config) Execute(ctx context.Context, r Request) ([]byte, error) {
	if c.Hostname != "cloud-hub" && c.Hostname != "cloud-worker" {
		return nil, invalid("unsupported hostname")
	}
	remote := c.Hostname == "cloud-worker"
	if err := r.validate(remote); err != nil {
		return nil, err
	}
	if remote {
		return c.remote(ctx, r)
	}
	return c.local(ctx, r)
}

func (c Config) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if c.Run != nil {
		return c.Run(ctx, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	// A child holding the SSH process's output pipe must not defeat the deadline.
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd.Output()
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// Render from the parsed request so a key-looking argument inside a title or
// note can never satisfy the remote key requirement. SSH uses a remote shell,
// not execve: leave only the fixed executable's tilde expansion unquoted.
func (r Request) remoteCommand() string {
	args := []string{r.Command}
	if r.ID > 0 {
		args = append(args, strconv.FormatInt(r.ID, 10))
	}
	if r.Command == "link" {
		args = append(args, r.Kind+":"+r.Ref)
	}
	if r.ExpectedVersion > 0 {
		args = append(args, "--expected-version", strconv.FormatInt(r.ExpectedVersion, 10))
	}
	if r.DueWaiting {
		args = append(args, "--due-waiting")
	}
	if r.Force {
		args = append(args, "--force")
	}
	for _, flag := range [][2]string{
		{"--project", r.Project}, {"--title", r.Title}, {"--done-means", r.DoneMeans},
		{"--status", r.Status}, {"--note", r.Note}, {"--wake-ref", r.WakeRef},
		{"--text", r.Text}, {"--reason", r.Reason}, {"--idempotency-key", r.IdempotencyKey},
	} {
		if flag[1] != "" {
			args = append(args, flag[0], flag[1])
		}
	}
	for i := range args {
		args[i] = shellQuote(args[i])
	}
	return "~/.local/bin/df-items --json " + strings.Join(args, " ")
}

var unreachable = &Error{Code: "hub_unreachable", Message: "no valid reply from cloud-hub", ExitCode: 3}

func (c Config) remote(ctx context.Context, r Request) ([]byte, error) {
	if c.SSHTimeout <= 0 {
		c.SSHTimeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, c.SSHTimeout)
	defer cancel()
	out, err := c.run(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "cloud-hub", r.remoteCommand())
	if ctx.Err() != nil {
		return nil, unreachable
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(bytes.TrimSpace(out)) == 0 {
		out = exit.Stderr
	}
	return remoteReply(out, err)
}

func remoteReply(out []byte, runErr error) ([]byte, error) {
	var envelope struct {
		Error jsontext.Value `json:"error"`
	}
	switch jsontext.Value(out).Kind() {
	case '{':
		if json.Unmarshal(out, &envelope) != nil {
			return nil, unreachable
		}
	case '[':
		if !jsontext.Value(out).IsValid() {
			return nil, unreachable
		}
	default:
		return nil, unreachable
	}
	if envelope.Error != nil {
		return nil, hubError(envelope.Error, out, runErr)
	}
	if runErr != nil {
		return nil, unreachable
	}
	return out, nil
}

func hubError(body, wire []byte, runErr error) error {
	var e Error
	if json.Unmarshal(body, &e) != nil || e.Code == "" || e.Message == "" || e.ExitCode < 2 || e.ExitCode > 5 {
		return unreachable
	}
	var exit interface{ ExitCode() int }
	if errors.As(runErr, &exit) && exit.ExitCode() != e.ExitCode {
		return unreachable
	}
	e.wire = wire
	return &e
}
