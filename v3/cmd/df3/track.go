package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"df3/internal/book"
	"df3/internal/tracking"
	"golang.org/x/sys/unix"
)

const trackHelp = `dfc track start|finish --write --project ID --input - --json TARGET [--spool-dir DIR]
dfc track flush --write --json --spool-dir DIR TARGET
TARGET: --book DB --fleet PATH (existing only) or --bridge URL --track-key-file FILE
URL is an http(s) loopback origin with an explicit port. FILE is private 0600 JSON:
reporter_id, projects (array), bearer, signing_key, optional usage_key (distinct, 32+ bytes).
For local host usage only, provision DB.track-usage-key (0600; key ID track-host-v1).
The default spool is DB.track or FILE.track; use that same directory for flush.
Only one strict v1 JSON record on stdin (16 KiB). No command or child process.
A pending receipt means durable, not delivered. Flush reports pending, oldest age and gaps.
Hooks must preserve the child exit separately; tracking never returns a reported exit code.`

var (
	errTrackFlags    = errors.New("TRACK_FLAGS")
	errTrackReported = errors.New("TRACK_FAILED")
)

// Parse the entire command before touching stdin. Unlike flag.FlagSet, reject
// repeated switches, positional arguments, '--' tails and explicit empty flags.
func trackOptions(args []string) (string, map[string]string, error) {
	if len(args) == 0 {
		return "", nil, errTrackFlags
	}
	phase := args[0]
	if phase != book.TrackPhaseStart && phase != book.TrackPhaseFinish && phase != "flush" {
		return "", nil, errTrackFlags
	}
	opt := map[string]string{}
	for i := 1; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		if opt[name] != "" {
			return "", nil, errTrackFlags
		}
		switch name {
		case "--json", "--write":
			if inline {
				return "", nil, errTrackFlags
			}
			value = "true"
		case "--input", "--project", "--book", "--fleet", "--bridge", "--track-key-file", "--spool-dir":
			if !inline {
				i++
				if i == len(args) {
					return "", nil, errTrackFlags
				}
				value = args[i]
			}
			if value == "" || strings.TrimSpace(value) != value || strings.HasPrefix(value, "-") && name != "--input" {
				return "", nil, errTrackFlags
			}
		default:
			return "", nil, errTrackFlags
		}
		opt[name] = value
	}
	local, remote := opt["--book"] != "", opt["--bridge"] != ""
	if local == remote || local != (opt["--fleet"] != "") || remote != (opt["--track-key-file"] != "") ||
		opt["--write"] == "" || opt["--json"] == "" {
		return "", nil, errTrackFlags
	}
	if phase == "flush" {
		if opt["--spool-dir"] == "" || opt["--input"] != "" || opt["--project"] != "" {
			return "", nil, errTrackFlags
		}
	} else if opt["--input"] != "-" || opt["--project"] == "" {
		return "", nil, errTrackFlags
	}
	if opt["--spool-dir"] == "" {
		path := opt["--book"]
		if remote {
			path = opt["--track-key-file"]
		}
		opt["--spool-dir"] = path + ".track"
	}
	return phase, opt, nil
}

func trackTarget(opt map[string]string) (*tracking.Outbox, error) {
	if opt["--bridge"] != "" {
		return tracking.Remote(opt["--spool-dir"], opt["--bridge"], opt["--track-key-file"])
	}
	path, err := filepath.Abs(opt["--fleet"])
	if err != nil {
		return nil, tracking.ErrTarget
	}
	real, err := filepath.EvalSymlinks(path)
	var st unix.Stat_t
	if err != nil || real != path || unix.Lstat(path, &st) != nil || st.Mode != unix.S_IFREG|0600 || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) {
		return nil, tracking.ErrTarget
	}
	var m manifest
	if readPolicy(path, &m) != nil {
		return nil, tracking.ErrTarget
	}
	var projects []string
	for _, e := range m.Projects {
		if e.Policy.Project != "" && e.Flat.Project != "" && e.Policy.Project != e.Flat.Project {
			return nil, tracking.ErrTarget
		}
		projects = append(projects, e.policy().Project)
	}
	return tracking.Local(opt["--spool-dir"], opt["--book"], projects)
}

// Only stable, allowlisted codes leave the process. In particular no flag,
// decoder, filesystem, SQLite, HTTP or server-provided error is interpolated.
func trackDiagnostic(w io.Writer, err error, stats tracking.Stats) error {
	code := "TRACK_FAILED"
	switch err {
	case errTrackFlags, book.ErrTrackInvalid, book.ErrTrackConflict, book.ErrTrackOrder,
		tracking.ErrTarget, tracking.ErrSpool, tracking.ErrSpace, tracking.ErrPending,
		tracking.ErrRejected, tracking.ErrProtocol, tracking.ErrGap:
		code = err.Error()
	}
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"error"`
		tracking.Stats
	}{code, stats})
	return errTrackReported
}

func runTrack(ctx context.Context, args []string, in io.Reader, out, diagnostics io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, err := fmt.Fprintln(out, trackHelp)
		return err
	}
	phase, opt, err := trackOptions(args)
	if err != nil {
		return trackDiagnostic(diagnostics, err, tracking.Stats{})
	}
	o, err := trackTarget(opt)
	if err != nil || phase != "flush" && !o.Allows(opt["--project"]) {
		return trackDiagnostic(diagnostics, tracking.ErrTarget, tracking.Stats{})
	}
	enc := json.NewEncoder(out)
	if phase == "flush" {
		stats, err := o.Flush(ctx)
		if enc.Encode(stats) != nil {
			return trackDiagnostic(diagnostics, errTrackReported, stats)
		}
		if err != nil {
			return trackDiagnostic(diagnostics, err, stats)
		}
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(in, tracking.MaxInput+1))
	if err != nil || len(raw) > tracking.MaxInput {
		return trackDiagnostic(diagnostics, book.ErrTrackInvalid, tracking.Stats{})
	}
	ack, stats, err := o.Submit(ctx, phase, opt["--project"], raw)
	if err != nil {
		reported := trackDiagnostic(diagnostics, err, stats)
		// Never fail open on a bad grant, invalid record, unsafe disk or
		// permanent rejection. A retryable *durable* receipt is nonfatal.
		if ack.ID == "" || err != tracking.ErrPending && err != book.ErrTrackOrder {
			return reported
		}
	} else if stats.Gaps > 0 {
		trackDiagnostic(diagnostics, tracking.ErrGap, stats)
	}
	if enc.Encode(ack) != nil {
		return trackDiagnostic(diagnostics, errTrackReported, stats)
	}
	return nil
}
