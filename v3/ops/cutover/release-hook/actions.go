package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/strict"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type action struct {
	name, branch, visibility string
	pins                     []string
}

// These names are also the only permitted site probe executables. All verbs
// and flags below are literals; no command line or URL lives in site.json.
var registry = map[string]action{
	"darkfactory":              {"factory-live", "main", "public", nil},
	"agent-catalog":            {"catalog-read", "main", "public", nil},
	"bsu-cabinet-skill":        {"cabinet-read", "main", "public", nil},
	"lh-interview-coach":       {"coach-read", "main", "public", []string{"listener"}},
	"hilbert-agent":            {"hilbert-read", "main", "public", nil},
	"music-restoration":        {"audio-read", "master", "public", []string{"reference", "baseline", "candidate"}},
	"autoresearcher":           {"research-read", "main", "public", []string{"baseline", "candidate"}},
	"armwrestling-world-model": {"model-read", "main", "private", nil},
}

func (a action) validPins(pins map[string]string) bool {
	if len(pins) != len(a.pins) {
		return false
	}
	for _, k := range a.pins {
		if !validDigest(pins[k]) {
			return false
		}
	}
	return true
}

func (h *hook) key(stage string) string {
	b := book.ReleaseBinding{Project: h.base.Project, Task: h.site.Task, AttemptID: h.site.Attempt, SHA: h.site.Candidate}
	return b.StageKey(stage)
}

// The rollback CLI carries B, never the later revert commit R. The service
// issues this permit only after verifying R and its tree under the fence.
func (h *hook) head(sha string) string {
	if sha == h.site.Candidate {
		if _, err := os.Lstat(filepath.Join(h.dir, "restore.json")); errors.Is(err, os.ErrNotExist) {
			return sha
		}
		return ""
	}
	var r struct {
		Manifest  string `json:"manifest"`
		Key       string `json:"key"`
		Commit    string `json:"commit"`
		TreeEqual bool   `json:"tree_equal"`
	}
	if sha != h.base.LastVerified || !exact(privateJSON(h.dir, "restore.json"), &r) || !r.TreeEqual ||
		r.Manifest != h.digest || r.Key != h.key(book.ReleaseRestore) || !release.SHA.MatchString(r.Commit) ||
		r.Commit == sha || r.Commit == h.site.Candidate {
		return ""
	}
	return r.Commit
}

func (h *hook) execute(parent context.Context, stage, verb, sha string) bool {
	if parent.Err() != nil || !release.SHA.MatchString(sha) {
		return false
	}
	timeout := 15 * time.Minute
	switch stage {
	case "ci", "deploy":
		if verb != stage || sha != h.site.Candidate {
			return false
		}
	case "rollback":
		if verb != stage || sha != h.base.LastVerified {
			return false
		}
	case "smoke":
		if verb != h.rule.name {
			return false
		}
		timeout = 300 * time.Second // controller imposes the enrolled (often shorter) timeout
	default:
		return false
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	head := h.head(sha)
	if head == "" || !h.observe(ctx, head) {
		return false
	}
	installed := sha
	switch stage {
	case "ci", "deploy":
		if !h.installed(h.base.LastVerified) || !h.checks(ctx) {
			return false
		}
		if stage == "ci" {
			installed = h.base.LastVerified
		} else if !h.observe(ctx, head) || !h.activate(ctx, book.ReleaseDeploy, sha, head) {
			return false
		}
	case "rollback":
		if !h.activate(ctx, book.ReleaseRestore, sha, head) {
			return false
		}
	case "smoke":
		if !h.installed(sha) || !h.probe(ctx, sha) {
			return false
		}
	}
	return h.observe(ctx, head) && h.installed(installed) && h.unchanged() && h.head(sha) == head && ctx.Err() == nil
}

type fields map[string]any

// Compare exact scalar observations, including mandatory false/zero values.
// Unknown keys, absent fields, numeric coercions and a bare success fail.
func (h *hook) evidence(ctx context.Context, tool string, want fields, args ...string) bool {
	raw, err := h.run(ctx, tool, args...)
	if err != nil || ctx.Err() != nil {
		return false
	}
	got, ok := strict.Object(raw)
	if !ok || len(got) != len(want) {
		return false
	}
	for key, value := range want {
		expected, err := json.Marshal(value)
		if err != nil || string(got[key]) != string(expected) {
			return false
		}
	}
	return true
}

func nonce() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// The independent read-only observer gets a challenge, NOT the expected head,
// remote, visibility or git askpass. This includes model-read and restoration.
func (h *hook) observe(parent context.Context, head string) bool {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	challenge := nonce()
	b := h.base
	return h.evidence(ctx, "observe", fields{
		"nonce": challenge, "full_name": b.Owner + "/" + b.Project, "clone_url": b.Remote,
		"visibility": h.rule.visibility, "private": h.rule.visibility == "private", "redirects": 0,
		"ref": "refs/heads/" + h.rule.branch, "sha": head,
	}, challenge)
}

func (h *hook) checks(ctx context.Context) bool {
	return h.evidence(ctx, "checks", fields{
		"clone_url": h.base.Remote, "ref": "refs/heads/" + h.rule.branch,
		"l1_sha": h.site.Candidate, "l1_sha256": h.site.L1SHA256, "l1_passed": true,
		"checks_sha": h.site.Candidate, "checks_passed": true,
	}, h.site.Candidate)
}

func (h *hook) probe(ctx context.Context, sha string) bool {
	primary := h.artifacts(sha)[h.site.Primary]
	pin := h.site.Probe["candidate"]
	if sha == h.base.LastVerified {
		pin = h.site.Probe["baseline"]
	}
	read := func(want fields, args ...string) bool {
		want["sha"], want["healthy"] = sha, true
		return h.evidence(ctx, h.rule.name, want, args...)
	}
	switch h.rule.name {
	case "factory-live":
		var live struct {
			SHA      string `json:"sha"`
			Healthy  bool   `json:"healthy"`
			PID      int    `json:"pid"`
			BuildSHA string `json:"build_sha"`
		}
		raw, err := h.run(ctx, "factory-live", "service-health")
		return err == nil && exact(raw, &live) && live.Healthy && live.SHA == sha && live.BuildSHA == sha &&
			processMatches(live.PID, primary) &&
			read(fields{"authenticated": true, "resource": "state", "mode": "live"}, "state") &&
			read(fields{"authenticated": true, "resource": "scorecard", "mode": "live"}, "scorecard") &&
			processMatches(live.PID, primary)
	case "catalog-read":
		const entry = "team-lead-contract"
		return read(fields{"entry": entry, "found": true}, "search", entry) &&
			read(fields{"entry": entry, "entry_sha256": primary}, "show", entry)
	case "cabinet-read":
		return read(fields{"skill_sha256": primary, "loaded": true, "personal": false, "submissions": 0}, "load", "--read-only", "--non-personal")
	case "coach-read":
		return read(fields{"listener_sha256": h.site.Probe["listener"], "https": true, "redirects": 0, "owner_status": 200, "anonymous_denied": true}, "owner-health")
	case "hilbert-read":
		return read(fields{"version": sha, "connected": true, "read_only": true}, "factory-status", "--read-only")
	case "audio-read":
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		f, err := openFile(filepath.Join(h.dir, "reference.pcm"), 0600)
		if err != nil {
			return false
		}
		defer f.Close()
		st, err := f.Stat()
		ref := h.site.Probe["reference"]
		return err == nil && st.Size() == 32000 && matches(f, ref) && h.evidence(ctx, "audio-read", fields{
			"sha": sha, "healthy": true, "input_sha256": ref, "output_sha256": pin, "frames": 16000, "uploads": 0,
		}, "reference", "--offline", "--frames", "16000")
	case "research-read":
		plan := func() bool {
			return read(fields{"plan_sha256": pin, "offline": true, "jobs": 0}, "plan", "--offline", "--dry-run")
		}
		return plan() && plan()
	case "model-read":
		return h.base.Visibility == "private" && read(fields{"metadata_sha256": primary, "local_only": true, "transfers": 0}, "metadata", "--local-only")
	}
	return false
}

func processMatches(pid int, expected string) bool {
	if pid <= 1 {
		return false
	}
	path := filepath.Join("/proc", strconv.Itoa(pid), "exe")
	st, err := os.Lstat(path)
	if err != nil || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	return matches(f, expected)
}

type activation struct {
	Stage    string `json:"stage"`
	Key      string `json:"key"`
	Manifest string `json:"manifest"`
	SHA      string `json:"sha"`
	Head     string `json:"head"`
	Nonce    string `json:"nonce"`
	Previous int    `json:"previous"`
}

type receipt struct {
	Key       string `json:"key"`
	SHA       string `json:"sha"`
	State     string `json:"state"`
	PID       int    `json:"pid"`
	Signature string `json:"signature"`
}

func peerPID(c *net.UnixConn) int {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0
	}
	var peer *unix.Ucred
	if raw.Control(func(fd uintptr) {
		peer, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}) != nil || peer == nil || peer.Uid != uint32(os.Geteuid()) {
		return 0
	}
	return int(peer.Pid)
}

// Never replace the running controller from a child process. An independently
// managed supervisor owns the durable stage key, replacement and journal
// resumption. A queued request, EOF or lost reply is NOT completion or retry.
func (h *hook) activate(ctx context.Context, stage, sha, head string) bool {
	self := h.base.Project == "darkfactory"
	name, previous := "activate.sock", 0
	if self {
		name, previous = "supervisor.sock", os.Getppid()
	}
	path := filepath.Join(h.dir, name)
	st, err := os.Lstat(path)
	if err != nil || st.Mode() != os.ModeSocket|0600 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return false
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	peer := peerPID(conn.(*net.UnixConn))
	if peer <= 1 || self && (peer == os.Getpid() || peer == previous || previous <= 1) ||
		!h.safeTargets() || stage == book.ReleaseDeploy && !h.installed(h.base.LastVerified) ||
		!h.unchanged() || h.head(sha) != head || ctx.Err() != nil {
		return false
	}
	req := activation{stage, h.key(stage), h.digest, sha, head, nonce(), previous}
	data, err := json.Marshal(req)
	if err != nil {
		return false
	}
	line := string(data) + "\n"
	if _, err = io.WriteString(conn, line); err != nil || conn.(*net.UnixConn).CloseWrite() != nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(conn, limit+1))
	var ack receipt
	if err != nil || len(raw) > limit || !exact(raw, &ack) || ack.Key != req.Key || ack.SHA != sha || ctx.Err() != nil {
		return false
	}
	key, keyErr := hex.DecodeString(h.site.ActivationKey)
	sig, sigErr := hex.DecodeString(ack.Signature)
	signed := line + ack.State + "\n" + strconv.Itoa(ack.PID) + "\n"
	if keyErr != nil || len(key) != ed25519.PublicKeySize || sigErr != nil || !ed25519.Verify(key, []byte(signed), sig) {
		return false
	}
	if self {
		return ack.State == "resumed" && ack.PID != peer && ack.PID != previous && ack.PID != os.Getpid() &&
			processMatches(ack.PID, h.artifacts(sha)[h.site.Primary])
	}
	return ack.State == "active" && ack.PID == 0
}
