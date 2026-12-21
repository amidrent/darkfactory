package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/strict"
	"df3/internal/usage"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type terminal struct {
	Address, Name, Cwd, State string
	PID                       int
	Argv                      []string
	Labels                    map[string]string
}
type binding struct {
	Address string
	PID     int
}

func hc(parent context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := coreCommand(ctx, args...)
	var out capBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		var reply struct{ Error struct{ Kind string } }
		if ctx.Err() == nil && json.Unmarshal(out.Bytes(), &reply) == nil && reply.Error.Kind == "not_found" {
			return nil, os.ErrNotExist
		}
		return nil, book.ErrDenied
	}
	return out.Bytes(), nil
}

func (t ticket) match(v terminal, b binding) bool {
	l := t.Terminal
	if l == nil || !ValidSpaceID(t.Space) || v.Name != t.Job.ID || v.Cwd != l.Dir || !slices.Equal(v.Argv, l.Argv) || v.State != "live" && v.State != "finished" {
		return false
	}
	if v.State == "finished" && v.PID == 0 {
		// After herdr-core restart/reboot, finished terminals may report PID 0.
		// Immutable Address, Name, Cwd, Argv, and nonce-derived Labels still gate ownership below.
	} else if v.PID <= 1 || b.PID != 0 && v.PID != b.PID {
		return false
	}
	if !terminalID.MatchString(strings.TrimPrefix(v.Address, l.target(""))) || l.target(filepath.Base(v.Address)) != v.Address {
		return false
	}
	if b.Address != "" && v.Address != b.Address {
		return false
	}
	return t.matchLabels(v.Labels)
}

func labelsMatchExact(got, want map[string]string) bool {
	for k, w := range want {
		if w == "" || got[k] != w {
			return false
		}
	}
	return true
}

func (t ticket) matchLabels(got map[string]string) bool {
	var hasDF, hasDF3 bool
	for k := range got {
		if strings.HasPrefix(k, "df.") {
			hasDF = true
		} else if strings.HasPrefix(k, "df3.") {
			hasDF3 = true
		}
	}
	if hasDF && hasDF3 {
		return false
	}
	if hasDF {
		return labelsMatchExact(got, t.labels())
	}
	if hasDF3 {
		return labelsMatchExact(got, t.legacyLabels())
	}
	return false
}

func (t ticket) inspect(ctx context.Context, b binding) (terminal, error) {
	var v terminal
	key := b.Address
	if key == "" {
		key = t.Terminal.target(t.Job.ID)
	}
	raw, err := hc(ctx, 4*time.Second, "get", "--json", "--", key)
	if err != nil {
		return v, err
	}
	if strict.Decode(raw, &v) != nil || !t.match(v, b) {
		return terminal{}, book.ErrDenied
	}
	return v, nil
}

// Never send a signal to a process ID or a reused human-readable terminal
// name. A fresh read must attest the immutable address and every owner label.
func (t ticket) finish(b binding) error {
	if b.PID <= 1 || b.Address == "" {
		return book.ErrDenied
	}
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	v, err := t.inspect(ctx, b)
	if err != nil {
		return err
	}
	if v.State == "finished" {
		return nil
	}
	_, keepErr := hc(ctx, 3*time.Second, "keep", "--off", "--json", "--", b.Address)
	if v, err = t.inspect(ctx, b); err != nil {
		return book.ErrDenied
	}
	if v.State == "finished" {
		return nil
	}
	if keepErr != nil {
		return keepErr
	}
	out, err := hc(ctx, 5*time.Second, "kill", "--json", "--", b.Address)
	if err != nil || strict.Decode(out, &v) != nil || !t.match(v, b) || v.State != "finished" {
		v, err = t.inspect(ctx, b)
		if err != nil || v.State != "finished" {
			return book.ErrDenied
		}
	}
	return nil
}

func (t ticket) start(ctx context.Context, path string, env map[string]string) (binding, error) {
	var b binding
	spawnErr := coreRPC(ctx, "terminal.run", t.command(env), &b)
	if spawnErr != nil || b.Address == "" {
		// An interrupted hc client is not evidence that spawn failed. Recover
		// only the same named PTY with this ticket's nonce-derived labels.
		b = binding{}
	}
	v, e := t.inspect(context.Background(), b)
	if e != nil || v.PID <= 1 {
		if spawnErr != nil {
			return binding{}, spawnErr
		}
		return binding{}, fault.New("HERDR_BINDING", "Check terminal command, cwd, labels, PID and native CLI startup")
	}
	b = binding{v.Address, v.PID}
	encoded, _ := json.Marshal(b)
	if Atomic(path+".terminal", encoded) != nil || Atomic(t.pidPath(path), []byte(strconv.Itoa(b.PID))) != nil {
		_ = t.finish(b)
		return binding{}, book.ErrDenied
	}
	return b, nil
}

func (t ticket) pidPath(path string) string {
	if l := t.Terminal; l != nil && l.Machine != "" {
		// A remote PID only has meaning to the agent on that machine.
		return filepath.Join(l.Root, t.Job.ID+".pid")
	}
	return path + ".pid"
}

var (
	devinRateLimitRe           = regexp.MustCompile(`(?s)Reached free model rate limit.*?reset in (\d+)\s+(seconds?|minutes?)`)
	devinRateLimitBuffer       = 10 * time.Second
	devinNoResponseSettleDelay = 2 * time.Second
)

const (
	// devinRateLimitMaxDelay caps the provider-reported reset delay eligible for auto-retry.
	// devinRateLimitBuffer (10s) is added as reset-clock slack on top of delay (max 190s total),
	// still bounded by the remaining ctx.Deadline() before sleeping.
	devinRateLimitMaxDelay   = 180 * time.Second
	devinRateLimitMaxRetries = 3
	devinRateLimitResumeMsg  = "Rate limit reset. Continue from your previous step without restarting and submit your exact result."

	devinNoResponseMaxRetries = 3
	devinNoResponseNeedle     = "Model returned no response"
	devinNoResponseResumeMsg  = "The model returned no response. Continue from your previous step without restarting and submit your exact result."
)

func countDevinNoResponse(screen []byte) int {
	return bytes.Count(screen, []byte(devinNoResponseNeedle))
}

func parseDevinRateLimit(screen []byte) (int, time.Duration, bool) {
	matches := devinRateLimitRe.FindAllSubmatch(screen, -1)
	if len(matches) == 0 {
		return 0, 0, false
	}
	last := matches[len(matches)-1]
	n, err := strconv.Atoi(string(last[1]))
	if err != nil || n < 0 || n > 10000 {
		return len(matches), 0, false
	}
	unit := time.Second
	if strings.HasPrefix(string(last[2]), "minute") {
		unit = time.Minute
	}
	return len(matches), time.Duration(n) * unit, true
}

func (t ticket) wait(ctx context.Context, b binding, m *mailbox) (Result, error) {
	tick := time.NewTicker(min(time.Second, t.Idle))
	defer tick.Stop()
	last := time.Now()
	var fingerprint [32]byte
	var rateLimitRetries, handledRateLimits int
	var noResponseRetries, handledNoResponses int
	drainAccepted := func() (Result, bool) {
		if m == nil {
			return Result{}, false
		}
		select {
		case r := <-m.accepted:
			return r, true
		default:
			return Result{}, false
		}
	}
	for {
		select {
		case r := <-m.accepted:
			return r, nil
		case <-ctx.Done():
			if r, ok := drainAccepted(); ok {
				return r, nil
			}
			return Result{}, ctx.Err()
		case <-tick.C:
		}
		v, err := t.inspect(ctx, b)
		if err != nil {
			if r, ok := drainAccepted(); ok {
				return r, nil
			}
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			return Result{}, fault.New("HERDR_LOST", "Lost ownership of the enrolled terminal")
		}
		if v.State == "finished" {
			if r, ok := drainAccepted(); ok {
				return r, nil
			}
			return Result{}, fault.New("CLI_EXIT", "Agent exited without submitting. Check CLI authentication and installation")
		}
		screen, err := hc(ctx, 3*time.Second, "read", "--json", "--lines", "0", "--", b.Address)
		if err == nil {
			current := sha256.Sum256(screen)
			if current != fingerprint {
				last = time.Now()
				fingerprint = current
			}
			if t.Job.Seat.Provider == "devin" {
				count, delay, ok := parseDevinRateLimit(screen)
				if count < handledRateLimits {
					handledRateLimits = count
				}
				if count > handledRateLimits {
					handledRateLimits = count
					waitDur := delay + devinRateLimitBuffer
					deadline, hasDeadline := ctx.Deadline()
					if ok && delay <= devinRateLimitMaxDelay && rateLimitRetries < devinRateLimitMaxRetries && (!hasDeadline || time.Until(deadline) > waitDur) {
						timer := time.NewTimer(waitDur)
						select {
						case r := <-m.accepted:
							timer.Stop()
							return r, nil
						case <-ctx.Done():
							timer.Stop()
							if r, ok := drainAccepted(); ok {
								return r, nil
							}
							return Result{}, ctx.Err()
						case <-timer.C:
						}
						_, _ = hc(ctx, 3*time.Second, "send", "--", b.Address, devinRateLimitResumeMsg)
						rateLimitRetries++
						last = time.Now()
					}
				}
				nrCount := countDevinNoResponse(screen)
				if nrCount < handledNoResponses {
					handledNoResponses = nrCount
				}
				if nrCount > handledNoResponses {
					handledNoResponses = nrCount
					deadline, hasDeadline := ctx.Deadline()
					if noResponseRetries < devinNoResponseMaxRetries && (!hasDeadline || time.Until(deadline) > devinNoResponseSettleDelay) {
						timer := time.NewTimer(devinNoResponseSettleDelay)
						select {
						case r := <-m.accepted:
							timer.Stop()
							return r, nil
						case <-ctx.Done():
							timer.Stop()
							if r, ok := drainAccepted(); ok {
								return r, nil
							}
							return Result{}, ctx.Err()
						case <-timer.C:
						}
						_, _ = hc(ctx, 3*time.Second, "send", "--", b.Address, devinNoResponseResumeMsg)
						noResponseRetries++
						last = time.Now()
					}
				}
			}
		} else if ctx.Err() != nil {
			if r, ok := drainAccepted(); ok {
				return r, nil
			}
			return Result{}, ctx.Err()
		}
		if time.Since(last) >= t.Idle {
			if r, ok := drainAccepted(); ok {
				return r, nil
			}
			return Result{}, context.DeadlineExceeded
		}
	}
}

func loadPendingReceipt(path string, t ticket) (Result, bool) {
	if path == "" || t.Nonce == "" {
		return Result{}, false
	}
	// Never decode a pending submission as a metered final result. Even a
	// copied, signed result must go through the host join again.
	var pending interactiveReply
	if readPrivate(path+".pending", maxMailboxRequestBytes, &pending) != nil ||
		pending.ID != t.Job.ID || pending.Nonce != t.Nonce || pending.Verdict == "" {
		return Result{}, false
	}
	return pending.result(), true
}

func reconcileInteractiveResult(m *mailbox, path string, t ticket, r Result, submitErr error) (Result, error) {
	fromPending := false
	if submitErr != nil {
		if m != nil {
			select {
			case accepted := <-m.accepted:
				r, submitErr = accepted, nil
			default:
			}
		}
		if submitErr != nil {
			if pending, ok := loadPendingReceipt(path, t); ok {
				r, submitErr, fromPending = pending, nil, true
			}
		}
	}
	r = interactiveWork(r)
	if submitErr == nil {
		if r.ID != t.Job.ID || r.Nonce != t.Nonce || r.Verdict == "" {
			return Result{}, book.ErrDenied
		}
		pinnedGitDir := ""
		if m != nil {
			pinnedGitDir = m.pinnedGitDir
		}
		if t.Terminal != nil && t.Terminal.GitPin != "" && (pinnedGitDir == "" || t.Terminal.GitPin != usageDigest([]byte(pinnedGitDir))) {
			return Result{}, fault.New("GITDIR_TAMPERED", "Worktree Git directory changed during the run")
		}
		if pinnedGitDir != "" {
			if err := verifyWorktreeGitDir(t.Job.Tree, pinnedGitDir); err != nil {
				return Result{}, err
			}
		}
		if fromPending {
			return t.Job.revalidatePending(r, pinnedGitDir)
		}
		r.Warning, submitErr = t.Job.checkReceiptPinned(r, pinnedGitDir)
	}
	return r, submitErr
}

// SupportsHeadlessPersist reports whether this Gateway permits automatic
// rotation from interactive_persist to headless_persist on timeout or quota limit.
func (g Gateway) SupportsHeadlessPersist() bool {
	return g.Interactive != nil && g.Interactive.AgyFallback
}

func (g Gateway) interact(parent context.Context, t ticket, path string) (Result, error) {
	if !ValidSpaceID(t.Space) {
		return Result{}, fault.New("HERDR_SPACE_MISSING", "Project lacks a valid Herdr Space ID; refusing to spawn terminal without strict project Space binding")
	}
	if t.Job.Space != "" && t.Job.Space != t.Space {
		return Result{}, fault.New("HERDR_SPACE_MISMATCH", "Job Herdr Space ID does not match enrolled project Space; refusing cross-space spawn")
	}
	cfg := g.Interactive.forSeat(t.Job.Seat)
	if !cfg.Valid(t.Job.Tree, g.Dir) || g.ExternalIsolation || g.Socket != "" {
		return Result{}, fault.New("HERDR_SETUP", "Check terminalroot, project space and interactive runner settings")
	}
	if !Clean(t.Job.Tree, t.Job.SHA) {
		return Result{}, fault.New("WORKTREE_DIRTY", "Expected a clean worktree at the assigned SHA")
	}
	var err error
	t.Terminal, err = newLaunch(t.Job, cfg)
	if err != nil {
		return Result{}, fault.New("CLI_POLICY", "Check the active model, agent role, effort and subscription policy")
	}
	gitDir, err := resolveCanonicalGitDir(t.Job.Tree)
	if err != nil {
		return Result{}, err
	}
	t.bindInteractive(gitDir)
	if err = saveTicket(path, t); err != nil {
		return Result{}, fault.New("TICKET_CREATE", "Check spool permissions and unique run ID")
	}
	lease, err := lockInteractive(path)
	if err != nil {
		return Result{}, err
	}
	defer lease.Close()
	ctx, cancel := context.WithTimeout(parent, t.Wall)
	defer cancel()
	m, err := openMailbox(ctx, cfg.Root, path, t)
	if err != nil {
		return Result{}, err
	}
	defer m.stop()
	env, err := launchEnv(ctx, cfg, t.Job, m.Addr().String())
	if err != nil {
		return Result{}, err
	}
	env["DF_RUN_PROOF"] = m.key
	env["DF3_RUN_PROOF"] = m.key
	capture, captureErr := startUsage(ctx, t, cfg.Home)
	if capture != nil {
		env["DF_USAGE_CHANNEL"] = usageHash(capture.open)
	}
	b, err := t.start(ctx, path, env)
	if err != nil {
		return Result{}, err
	}
	r, submitErr := t.wait(ctx, b, m)
	cancel()
	m.stop()
	if err = t.finish(b); err != nil {
		return Result{}, fault.New("HERDR_FENCE", "Terminal ownership changed. Inspect the run before retrying")
	}
	_ = os.Remove(t.pidPath(path))
	return t.finalizeInteractive(path, b, m, r, submitErr, capture, captureErr)
}

// Normal completion, cancellation, timeout and crash recovery share the same
// ordering: terminal fenced, producer flushed, work checked, usage joined.
func (t ticket) finalizeInteractive(path string, b binding, m *mailbox, r Result, submitErr error, capture *usageCapture, captureErr error) (Result, error) {
	if _, err := os.Lstat(path + ".result"); !os.IsNotExist(err) {
		return Receipt(path) // never overwrite evidence or re-seal a closed run
	}
	var accounting usage.Accounting
	if capture != nil {
		accounting, captureErr = capture.seal(b)
	}
	r, submitErr = reconcileInteractiveResult(m, path, t, r, submitErr)
	if submitErr != nil {
		r = Result{ID: t.Job.ID, SHA: t.Job.SHA, Verdict: "ERROR", Reason: fault.Text(submitErr, "CLI_RECEIPT · Check terminal exit and worktree state")}
		if errors.Is(submitErr, context.DeadlineExceeded) {
			r.Verdict = "TIMEOUT"
			r.Reason = "CLI_TIMEOUT · Check authentication, interactive prompts and wall or idle limits"
		}
	}
	r.Nonce = t.Nonce
	if captureErr != nil {
		r = untrustedUsage(r)
	} else if capture != nil {
		r = withUsage(r, accounting)
	}
	blob, err := json.Marshal(r)
	if err != nil {
		return Result{}, err
	}
	if err = Atomic(path+".result", blob); err != nil {
		return Result{}, err
	}
	_ = os.Remove(path + ".pending")
	return Receipt(path)
}

// Live reconciles a stopped controller without trusting a reused name or PID.
// Uncertain observations retain the lease. A recovered reply remains private
// evidence and cannot promote a patch or approve a release by itself.
func Live(spool, id string) bool {
	if !filepath.IsLocal(id) || filepath.Base(id) != id {
		return false
	}
	path := filepath.Join(spool, id)
	var t ticket
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if err := strict.Decode(data, &t); err != nil || t.Job.ID != id || t.Nonce == "" {
		return errors.Is(err, usage.ErrScope) // never release a changed launch
	}
	if t.Terminal == nil {
		if t.Image != "" {
			return containerPID(t) != ""
		}
		return false
	}
	if strings.HasPrefix(t.Nonce, interactiveNonce) {
		lease, lockErr := lockInteractive(path)
		if lockErr != nil {
			return true // a running controller still owns finalization
		}
		defer lease.Close()
	}
	var b binding
	if data, err = os.ReadFile(path + ".terminal"); err == nil {
		if strict.Decode(data, &b) != nil || b.PID <= 1 || b.Address == "" {
			return true
		}
	} else if !os.IsNotExist(err) {
		return true
	}
	v, err := t.inspect(context.Background(), b)
	if errors.Is(err, os.ErrNotExist) {
		// Disappearance isn't a flush acknowledgement. Only a previously
		// sealed measurement can be recovered without the terminal.
		return t.recoverInteractive(path, b, false)
	}
	if err != nil {
		return true
	}
	if b.Address == "" {
		b = binding{v.Address, v.PID}
	}
	if v.State == "live" {
		st, e := os.Lstat(path + ".pending")
		ready := e == nil && st.Mode().IsRegular() && time.Since(st.ModTime()) > time.Second
		if ready {
			_, ready = loadPendingReceipt(path, t)
		}
		if !ready && time.Since(time.UnixMilli(t.Terminal.Created)) < t.Wall {
			return true
		}
		if t.finish(binding{v.Address, v.PID}) != nil {
			return true
		}
	}
	_ = os.Remove(t.pidPath(path))
	return t.recoverInteractive(path, b, true)
}

func (t ticket) recoverInteractive(path string, b binding, finished bool) bool {
	if !strings.HasPrefix(t.Nonce, interactiveNonce) {
		return false
	}
	if _, err := os.Lstat(path + ".result"); !os.IsNotExist(err) {
		return false // Receipt verifies the signed join on every ingest
	}
	// Re-check Git at the work gate, independently of the measurement. A
	// failed checkout is not a reason to discard verified usage.
	gitDir, _ := resolveCanonicalGitDir(t.Job.Tree)
	var capture *usageCapture
	var captureErr error
	if os.Getenv("DF_USAGE_DIR") != "" && t.usageRequest().Op != "" {
		capture, captureErr = loadUsage(t.Job.ID, t.Nonce)
		if capture != nil && capture.open.Launch != t.launchDigest() {
			capture, captureErr = nil, usage.ErrScope
		}
	}
	if !finished {
		if capture == nil {
			return false
		}
		sealed, err := capture.receipt(&b)
		if err != nil {
			return false
		}
		capture.recovered = &sealed
	}
	submitErr := fault.New("CLI_EXIT", "Terminal stopped before the controller recorded a result")
	if time.Since(time.UnixMilli(t.Terminal.Created)) >= t.Wall {
		submitErr = context.DeadlineExceeded
	}
	_, err := t.finalizeInteractive(path, b, &mailbox{pinnedGitDir: gitDir}, Result{}, submitErr, capture, captureErr)
	// Receipt was missing at the start of this reconciliation pass. Retain
	// the lease once so the next pass reads the newly published result.
	return err == nil
}
