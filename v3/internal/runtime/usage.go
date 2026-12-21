package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"df3/internal/strict"
	"df3/internal/usage"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	interactiveNonce = "pty1:"
	usageSidecarMax  = 16 << 10
	usageFlush       = 2 * time.Second
)

var usageRunID = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// DF_USAGE_DIR is the controller's private enrollment, never a CLI session
// directory. An empty setting disables collection. The service manager gives
// the controller an anonymous, sealed descriptor with two independent 32-byte
// keys (producer verification, host signing). Only the first key is shared
// with the isolated native exporter. No key file in a CLI home, terminal
// environment, submission capability or writable session log is authoritative.
type usageHost struct {
	dir            string
	root           usagePeer
	producer, host *usage.Signer
}

// Consume the anonymous key handle once at controller startup. Even leaving
// a sealed, close-on-exec handle open during the run risks exposing it via
// procfs to a same-user tool. Never reopen a path selected by result JSON.
var controllerUsage = readUsageEnrollment()

func readUsageEnrollment() usageHost {
	dir := os.Getenv("DF_USAGE_DIR")
	fd, err := strconv.Atoi(os.Getenv("DF_USAGE_KEYS_FD"))
	if dir == "" || err != nil || fd < 3 {
		return usageHost{}
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 0 || st.Size != 64 {
		return usageHost{}
	}
	const required = unix.F_SEAL_WRITE | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW
	seals, err := unix.FcntlInt(uintptr(fd), unix.F_GET_SEALS, 0)
	if err != nil || seals&required != required {
		return usageHost{}
	}
	var keys [64]byte
	defer clear(keys[:])
	var zero [32]byte
	if n, err := unix.Pread(fd, keys[:], 0); err != nil || n != len(keys) || bytes.Equal(keys[:32], keys[32:]) ||
		bytes.Equal(keys[:32], zero[:]) || bytes.Equal(keys[32:], zero[:]) {
		return usageHost{}
	}
	root, err := usageRoot(dir)
	if err != nil {
		return usageHost{}
	}
	producer, _ := usage.NewSigner("interactive-producer-v1", keys[:32])
	host, _ := usage.NewSigner("interactive-host-v1", keys[32:])
	return usageHost{dir, root, producer, host}
}

func usageRoot(dir string) (usagePeer, error) {
	var st unix.Stat_t
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" || unix.Lstat(dir, &st) != nil ||
		st.Mode != unix.S_IFDIR|0700 || st.Uid != uint32(os.Geteuid()) {
		return usagePeer{}, usage.ErrUntrusted
	}
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return usagePeer{}, usage.ErrUntrusted
	}
	return usagePeer{st.Dev, st.Ino, st.Uid}, nil
}

func enrolledUsageHost(dir string) (usageHost, error) {
	h := controllerUsage
	if root, err := usageRoot(dir); err != nil || dir != h.dir || h.root != root {
		return usageHost{}, usage.ErrUntrusted
	}
	return h, nil
}

func usageDigest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Only fixed-schema structs and strings are used for these commitments.
func usageHash(v any) string {
	b, _ := json.Marshal(v)
	return usageDigest(b)
}

// Use a protected producer pipe, not a path supplied by the exporter. Pin the
// socket across open and seal, also across controller restarts. A same-UID
// socket alone proves nothing: both replies require producer attestations.
type usagePeer struct {
	Dev, Ino uint64
	UID      uint32
}

func usageSocket(path string) (usagePeer, error) {
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFSOCK || st.Mode&0077 != 0 || st.Nlink != 1 {
		return usagePeer{}, usage.ErrUntrusted
	}
	return usagePeer{st.Dev, st.Ino, st.Uid}, nil
}

// Wire contract: one JSON header line followed by exactly Size bytes and
// EOF. "open" reserves an exclusive stream BEFORE terminal.run. The service
// resolves the Book attempt by RunID (Job does not carry it), pins the native
// session/version and commits the pre-launch prefix of any resumed rollout.
// "seal" must fence the actual terminal and flush all native records. The
// exporter must not accept data from holders of the public correlation tag.
type usagePacket struct {
	Op, Executable, Mode, Provider, Launch string
	Scope                                  usage.Scope
	Peer                                   usagePeer
	Version, PrefixSHA256                  string
	Billing                                usage.BillingMode
	Terminal                               binding
	Size                                   int64
	NativeSeal, Proof                      usage.Attestation
}

func (p usagePacket) manifest(data []byte) usage.Record {
	proof := p.Proof
	p.Proof = usage.Attestation{}
	return usage.Record{ID: "pipe-v1:" + usageHash(p) + ":" + usageDigest(data), Scope: p.Scope,
		Accounting: usage.UnknownAccounting(), Attestation: proof}
}

func (h usageHost) exchange(parent context.Context, request usagePacket) (usagePacket, []byte, error) {
	ctx, cancel := context.WithTimeout(parent, usageFlush)
	defer cancel()
	path := filepath.Join(h.dir, "producer.sock")
	if peer, err := usageSocket(path); err != nil || peer != request.Peer {
		return usagePacket{}, nil, usage.ErrUntrusted
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return usagePacket{}, nil, usage.ErrUntrusted
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	if c.SetDeadline(deadline) != nil {
		return usagePacket{}, nil, usage.ErrUntrusted
	}
	raw, err := c.(*net.UnixConn).SyscallConn()
	var cred *unix.Ucred
	if err != nil || raw.Control(func(fd uintptr) {
		cred, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}) != nil || cred == nil || cred.Uid != request.Peer.UID || json.NewEncoder(c).Encode(request) != nil {
		return usagePacket{}, nil, usage.ErrUntrusted
	}
	reader := bufio.NewReaderSize(c, usageSidecarMax)
	line, err := reader.ReadSlice('\n')
	var reply usagePacket
	if err != nil || strict.Decode(line, &reply) != nil || reply.Size < 0 || reply.Size > usage.MaxJSONLSessionBytes {
		return usagePacket{}, nil, usage.ErrUntrusted
	}
	// Only the producer-discovered fields may change at open. At seal every
	// binding field, including the end of the measurement window, is fixed.
	want := request
	if request.Op == "open" {
		want.Scope.Attempt, want.Scope.Session, want.Scope.StartOffset = reply.Scope.Attempt, reply.Scope.Session, reply.Scope.StartOffset
		want.Version, want.PrefixSHA256, want.Billing = reply.Version, reply.PrefixSHA256, reply.Billing
	} else {
		want.Size, want.NativeSeal = reply.Size, reply.NativeSeal
	}
	want.Proof = reply.Proof
	if reply != want {
		return usagePacket{}, nil, usage.ErrScope
	}
	data, err := io.ReadAll(io.LimitReader(reader, reply.Size+1))
	peer, statErr := usageSocket(path)
	if err != nil || statErr != nil || peer != request.Peer || int64(len(data)) != reply.Size ||
		h.producer.VerifyRecord(reply.manifest(data)) != nil {
		return usagePacket{}, nil, usage.ErrUntrusted
	}
	return reply, data, nil
}

func (p usagePacket) supported() bool {
	switch p.Scope.Backend {
	case "pi":
		return p.Version == strconv.Itoa(usage.PiSessionVersion)
	case "codex":
		return p.Version == usage.CodexCLIVersion || p.Version == usage.CodexCLIVersionV178
	case "agy":
		return p.Version == usage.AGYVersion && p.Scope.StartOffset == 0 && p.Billing.Valid() && (p.Provider == "google" || p.Provider == "anthropic")
	}
	return false
}

func (h usageHost) decode(p usagePacket, data []byte) (usage.Accounting, error) {
	if !p.supported() || len(data) == 0 || len(data) > usage.MaxJSONLSessionBytes || data[len(data)-1] != '\n' ||
		p.Scope.StartOffset < 0 || p.Scope.StartOffset > int64(len(data)) || usageDigest(data[:p.Scope.StartOffset]) != p.PrefixSHA256 {
		return usage.Accounting{}, usage.ErrUntrusted
	}
	switch p.Scope.Backend {
	case "pi":
		session, err := usage.DecodePiJSONL(data)
		if err != nil {
			return usage.Accounting{}, usage.ErrUntrusted
		}
		bound, err := session.Bind(p.Scope)
		for _, record := range bound.Records {
			if record.Provider != p.Provider {
				return usage.Accounting{}, usage.ErrScope
			}
		}
		return bound.Accounting, err
	case "codex":
		rollout, err := usage.DecodeCodexRollout(data)
		if err != nil || rollout.CLIVersion != p.Version {
			return usage.Accounting{}, usage.ErrUntrusted
		}
		bound, err := rollout.Bind(p.Scope)
		return bound.Accounting, err
	case "agy":
		return h.decodeNative(p, data)
	}
	return usage.Accounting{}, usage.ErrUntrusted
}

func (h usageHost) decodeNative(p usagePacket, data []byte) (usage.Accounting, error) {
	format := usage.AGYGoogle
	if p.Provider == "anthropic" {
		format = usage.AGYAnthropic
	}
	b := usage.NativeBinding{Scope: p.Scope, Provider: p.Provider, Version: p.Version, Format: format, BillingMode: p.Billing}
	var frames []usage.NativeFrame
	for line := range bytes.SplitSeq(data[:len(data)-1], []byte{'\n'}) {
		var frame struct {
			AtMS      int64
			Data      json.RawMessage
			BilledUSD string
		}
		if len(line) > usage.MaxJSONLRecordBytes || strict.Decode(line, &frame) != nil || len(frame.Data) == 0 {
			return usage.Accounting{}, usage.ErrUntrusted
		}
		frames = append(frames, usage.NativeFrame{AtMS: frame.AtMS, Data: frame.Data, BilledUSD: frame.BilledUSD})
	}
	decoded, err := (usage.NativeAdapter{Producer: h.producer, Host: h.host}).Decode(b, frames, p.NativeSeal)
	if err != nil {
		return usage.Accounting{}, usage.ErrUntrusted
	}
	t := decoded.Totals
	a := usage.UnknownAccounting()
	if t.Records != 0 && t.KnownTokenRecords == t.Records {
		a.Tokens = usage.Tokens{Known: true, In: t.InputTokens, Out: t.OutputTokens}
		if t.KnownCacheRecords == t.Records {
			a.Tokens.CacheKnown, a.Tokens.Cached, a.Tokens.CacheWrite = true, t.CacheReadTokens, t.CacheWriteTokens
		}
	}
	if t.Records != 0 && t.KnownCostRecords == t.Records {
		a.Cost = usage.Cost{Known: true, Micro: t.CostMicro, Source: usage.SourceProvider}
	}
	return a, a.Validate()
}

// Sidecars are create-once, bounded and private. Never follow links (including
// parent components), block on a FIFO, or continue after replacement/truncation.
func readPrivate(path string, limit int64, dst any) error {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st, after unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size <= 0 || st.Size > limit {
		return usage.ErrUntrusted
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) != st.Size || unix.Lstat(path, &after) != nil || after.Dev != st.Dev || after.Ino != st.Ino || after.Ctim != st.Ctim || strict.Decode(raw, dst) != nil {
		return usage.ErrUntrusted
	}
	return nil
}

// A running controller and a restarting reconciler must never race to
// seal the producer or publish two different final verdicts.
func lockInteractive(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func saveUsage(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil || len(data) > usageSidecarMax {
		return usage.ErrUntrusted
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".usage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil || unix.Renameat2(unix.AT_FDCWD, f.Name(), unix.AT_FDCWD, path, unix.RENAME_NOREPLACE) != nil {
		return usage.ErrUntrusted
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type usageCapture struct {
	usageHost
	open      usagePacket
	recovered *usage.Accounting // verified before releasing a vanished terminal; never re-open the pipe
}

func (c usageCapture) path() string {
	return filepath.Join(c.dir, c.open.Scope.RunID+".usage")
}

func (t ticket) launchDigest() string {
	return usageHash([]any{t.Job.ID, t.Job.Task, t.Job.Role, t.Job.Seat, t.Job.SHA, t.Space, t.Terminal})
}

// Receipt compares the result nonce to the ticket nonce. Commit the resolved
// launch into that nonce as well, so editing the ticket's mode/model/argv on
// restart cannot preserve the join. Pre-upgrade and batch tickets are opaque.
func (t *ticket) bindInteractive(gitDir string) {
	t.Terminal.GitPin = usageDigest([]byte(gitDir))
	t.Nonce = interactiveNonce + t.Nonce + ":" + t.launchDigest()
}

func (t *ticket) UnmarshalJSON(data []byte) error {
	type wire ticket
	if err := json.Unmarshal(data, (*wire)(t)); err != nil {
		return err
	}
	marked := strings.HasPrefix(t.Nonce, interactiveNonce)
	if marked != (t.Terminal != nil && t.Terminal.GitPin != "") || marked && !strings.HasSuffix(t.Nonce, ":"+t.launchDigest()) {
		return usage.ErrScope
	}
	return nil
}

func (t ticket) usageRequest() usagePacket {
	l := t.Terminal
	backend, provider, model := l.usageRoute(t.Job.Seat)
	if backend == "" {
		return usagePacket{}
	}
	return usagePacket{Op: "open", Executable: filepath.Base(l.Argv[0]), Mode: l.Mode, Provider: provider,
		Launch: t.launchDigest(),
		Scope:  usage.Scope{RunID: t.Job.ID, LaunchNonce: t.Nonce, Backend: backend, Model: model, StartMS: l.Created, EndMS: l.Created}}
}

func startUsage(ctx context.Context, t ticket, home string) (*usageCapture, error) {
	dir := os.Getenv("DF_USAGE_DIR")
	if dir == "" {
		return nil, nil
	}
	req := t.usageRequest()
	if req.Op == "" {
		return nil, nil // no native capability on this route
	}
	h, err := enrolledUsageHost(dir)
	if err != nil || !usageRunID.MatchString(t.Job.ID) || inside(t.Job.Tree, dir) || inside(home, dir) || inside(t.Terminal.Root, dir) {
		return nil, usage.ErrUntrusted
	}
	req.Peer, err = usageSocket(filepath.Join(dir, "producer.sock"))
	if err != nil {
		return nil, err
	}
	p, _, err := h.exchange(ctx, req)
	if err != nil || !p.supported() || p.Scope.StartOffset > usage.MaxJSONLSessionBytes || len(p.PrefixSHA256) != 64 ||
		p.Scope.StartOffset == 0 && p.PrefixSHA256 != usageDigest(nil) {
		return nil, usage.ErrUntrusted
	}
	c := &usageCapture{usageHost: h, open: p}
	// Reserve each isolated native session exactly once, including across
	// concurrent launches and restarts. A resumed prefix can predate the run.
	if saveUsage(c.claimPath(), usageHash(p)) != nil || saveUsage(c.path()+".meta", p) != nil {
		return nil, usage.ErrUntrusted
	}
	return c, nil
}

func (c usageCapture) claimPath() string {
	return filepath.Join(c.dir, "session-"+usageHash([2]string{c.open.Scope.Backend, c.open.Scope.Session}))
}

func loadUsage(id, nonce string) (*usageCapture, error) {
	h, err := enrolledUsageHost(os.Getenv("DF_USAGE_DIR"))
	if err != nil || !usageRunID.MatchString(id) {
		return nil, usage.ErrUntrusted
	}
	var p usagePacket
	if readPrivate(filepath.Join(h.dir, id+".usage.meta"), usageSidecarMax, &p) != nil || p.Op != "open" || p.Scope.RunID != id ||
		p.Scope.LaunchNonce != nonce || !strings.HasSuffix(nonce, ":"+p.Launch) || !p.supported() || h.producer.VerifyRecord(p.manifest(nil)) != nil {
		return nil, usage.ErrUntrusted
	}
	c := &usageCapture{usageHost: h, open: p}
	var claim string
	if readPrivate(c.claimPath(), usageSidecarMax, &claim) != nil || claim != usageHash(p) {
		return nil, usage.ErrUntrusted
	}
	return c, nil
}

func (c usageCapture) receipt(terminal *binding) (usage.Accounting, error) {
	var r usage.Record
	if err := readPrivate(c.path(), usageSidecarMax, &r); err != nil {
		return usage.Accounting{}, err
	}
	want := c.open.Scope
	want.EndMS = r.Scope.EndMS
	terminalHash, ok := strings.CutPrefix(r.ID, "interactive-v1:"+usageHash(c.open)+":")
	if !ok || len(terminalHash) != 64 || terminal != nil && terminalHash != usageHash(*terminal) || r.Scope != want || c.host.VerifyRecord(r) != nil {
		return usage.Accounting{}, usage.ErrUntrusted
	}
	return r.Accounting, nil
}

// Only after an attested terminal exit. A cancelled job's context cannot
// cancel this bounded flush. Existing receipts are verified, never replaced.
func (c usageCapture) seal(b binding) (usage.Accounting, error) {
	if c.recovered != nil {
		return *c.recovered, nil
	}
	current, err := loadUsage(c.open.Scope.RunID, c.open.Scope.LaunchNonce)
	if err != nil || current.open != c.open || b.Address == "" {
		return usage.Accounting{}, usage.ErrUntrusted
	}
	if a, err := c.receipt(&b); !errors.Is(err, os.ErrNotExist) {
		return a, err
	}
	req := c.open
	req.Op, req.Terminal, req.Scope.EndMS, req.Proof = "seal", b, time.Now().UnixMilli(), usage.Attestation{}
	p, data, err := c.exchange(context.Background(), req)
	if err != nil {
		return usage.Accounting{}, err
	}
	a, err := c.decode(p, data)
	if err != nil {
		return usage.Accounting{}, usage.ErrUntrusted
	}
	r, err := c.host.SignRecord("interactive-v1:"+usageHash(c.open)+":"+usageHash(b), p.Scope, a)
	if err != nil || saveUsage(c.path(), r) != nil {
		return usage.Accounting{}, usage.ErrUntrusted
	}
	return a, nil
}

// Only work fields may cross from a mailbox, pending reply or verdict. This
// allowlist also removes legacy unflagged counters, quota and charge claims.
type interactiveReply struct {
	ID, Nonce, SHA, Verdict, Evidence, Finding, Warning, Reason string
	NoChanges                                                   bool
	Steps                                                       []Step
}

func (r interactiveReply) result() Result {
	return Result{ID: r.ID, Nonce: r.Nonce, SHA: r.SHA, Verdict: r.Verdict, NoChanges: r.NoChanges,
		Evidence: r.Evidence, Finding: r.Finding, Steps: r.Steps, Warning: r.Warning, Reason: r.Reason}
}

func interactiveWork(r Result) Result {
	return interactiveReply{r.ID, r.Nonce, r.SHA, r.Verdict, r.Evidence, r.Finding, r.Warning, r.Reason, r.NoChanges, r.Steps}.result()
}

func withUsage(work Result, a usage.Accounting) Result {
	r := interactiveWork(work)
	r.TokensKnown, r.TokensIn, r.TokensOut = a.Tokens.Known, int(a.Tokens.In), int(a.Tokens.Out)
	r.CacheKnown, r.CachedTokens = a.Tokens.CacheKnown, int(a.Tokens.Cached)
	r.CostKnown, r.CostMicro, r.UsageSource = a.Cost.Known, int(a.Cost.Micro), string(a.Cost.Source)
	r.RateVersion, r.TariffDigest = a.Cost.RateVersion, a.Cost.TariffDigest
	r.ChargeKnown, r.ChargeMicro = a.Charge.Known, int(a.Charge.Micro)
	return r
}

func untrustedUsage(r Result) Result {
	r = interactiveWork(r)
	if !strings.Contains(r.Warning, usage.ErrUntrusted.Error()) {
		r.Warning = strings.TrimSpace(r.Warning + " " + usage.ErrUntrusted.Error())
	}
	return r
}

// Receipt is also called directly by crash reconciliation, before Live. Mark
// new interactive nonces at ticket creation so a missing proof cannot downgrade
// their counters to legacy/batch JSON. No path is taken from the result; only
// the validated run ID can select a record in the controller enrollment.
func (r *Result) UnmarshalJSON(data []byte) error {
	type wire Result
	var v wire
	if err := json.Unmarshal(data, &v); err != nil {
		// A malformed counter must not erase otherwise recoverable work.
		var work interactiveReply
		if json.Unmarshal(data, &work) != nil || !strings.HasPrefix(work.Nonce, interactiveNonce) {
			return err
		}
		*r = untrustedUsage(work.result())
		return nil
	}
	*r = Result(v)
	if !strings.HasPrefix(r.Nonce, interactiveNonce) || reflect.DeepEqual(*r, interactiveWork(*r)) {
		return nil
	}
	if c, err := loadUsage(r.ID, r.Nonce); err == nil {
		if a, err := c.receipt(nil); err == nil && reflect.DeepEqual(*r, withUsage(*r, a)) {
			return nil
		}
	}
	*r = untrustedUsage(*r)
	return nil
}
