// Command release-hook is installed as four separate, pinned executables by
// the service. Neither the checkout nor the caller selects a configuration.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/strict"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const limit = 64 << 10

// Keep the controller/generator's closed binding.json schema intact. In
// particular, artifacts here always describes the last verified baseline B.
type binding struct {
	ID              string            `json:"id"`
	Project         string            `json:"project"`
	Repo            string            `json:"repo"`
	Owner           string            `json:"owner"`
	Remote          string            `json:"remote"`
	Visibility      string            `json:"visibility"`
	Branch          string            `json:"branch"`
	Machine         string            `json:"machine"`
	TerminalMachine string            `json:"terminalmachine"`
	LastVerified    string            `json:"lastverified"`
	SHA256          map[string]string `json:"sha256"`
	Artifacts       map[string]string `json:"artifacts"`
}

// site.json is the independent, service-approved D-116 target manifest for
// one attempt. Its raw digest, not a reserialization, identifies the target.
type manifest struct {
	BindingSHA256 string            `json:"binding_sha256"`
	Task          string            `json:"task"`
	Attempt       string            `json:"attempt"`
	Candidate     string            `json:"candidate"`
	L1SHA256      string            `json:"l1_sha256"`
	Artifacts     map[string]string `json:"artifacts"`
	Revision      string            `json:"revision"`
	Primary       string            `json:"primary"`
	Tools         map[string]string `json:"tools"`
	Probe         map[string]string `json:"probe"`
	ActivationKey string            `json:"activation_key"`
}

type hook struct {
	dir, digest string
	base        binding
	site        manifest
	rule        action
	run         func(context.Context, string, ...string) ([]byte, error)
}

var (
	bindingID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	coreID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
	journalID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	ownerID   = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validDigest(s string) bool { return hexDigest.MatchString(s) && strings.Trim(s, "0") != "" }

// All wire structs are flat, with explicit, mandatory, case-sensitive keys.
// strict.Object also rejects duplicate (including nested) keys and trailing JSON.
func exact[T any](data []byte, dst *T) bool {
	obj, ok := strict.Object(data)
	t := reflect.TypeFor[T]()
	if !ok || len(obj) != t.NumField() {
		return false
	}
	for i := range t.NumField() {
		v := obj[t.Field(i).Tag.Get("json")]
		if v == nil || string(v) == "null" {
			return false
		}
	}
	return json.Unmarshal(data, dst) == nil
}

func clean(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, "\x00\r\n\t")
}

func under(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

func serviceDir(path string, private bool) bool {
	st, err := os.Lstat(path)
	real, resolveErr := filepath.EvalSymlinks(path)
	return clean(path) && err == nil && resolveErr == nil && real == path && st.IsDir() &&
		st.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid()) && st.Mode().Perm()&0022 == 0 &&
		(!private || st.Mode() == os.ModeDir|0700)
}

// Open before checking identity. Never follow a link in any component, block
// on a FIFO, or reopen a tool by name between digest verification and exec.
func openFile(path string, mode os.FileMode) (*os.File, error) {
	if !clean(path) {
		return nil, book.ErrDenied
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOCTTY, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, book.ErrDenied
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0022 == 0 {
		stat := st.Sys().(*syscall.Stat_t)
		if stat.Nlink == 1 && (stat.Uid == uint32(os.Geteuid()) || mode == 0 && stat.Uid == 0) && (mode == 0 || st.Mode() == mode) {
			return f, nil
		}
	}
	f.Close()
	return nil, book.ErrDenied
}

func privateJSON(dir, name string) []byte {
	f, err := openFile(filepath.Join(dir, name), 0600)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil
	}
	return data
}

func matches(f *os.File, want string) bool {
	h := sha256.New()
	_, err := io.Copy(h, f)
	return err == nil && hex.EncodeToString(h.Sum(nil)) == want
}

func pinned(path, want string, mode os.FileMode) bool {
	f, err := openFile(path, mode)
	if err != nil {
		return false
	}
	defer f.Close()
	return matches(f, want)
}

func protectedTree(dir string) bool {
	// project, release-bindings, df, .config, service home
	for i := range 5 {
		if !serviceDir(dir, i < 2) {
			return false
		}
		dir = filepath.Dir(dir)
	}
	return true
}

func load(home, dir string) (*hook, error) {
	project := filepath.Base(dir)
	rule, ok := registry[project]
	root := filepath.Join(home, ".config", "df", "release-bindings")
	if !ok || !release.Allowed(project) || !clean(home) || dir != filepath.Join(root, project) || !protectedTree(dir) {
		return nil, book.ErrDenied
	}
	raw, target := privateJSON(dir, "binding.json"), privateJSON(dir, "site.json")
	h := &hook{dir: dir, digest: digest(target), rule: rule}
	b, m := &h.base, &h.site
	if !exact(raw, b) || !exact(target, m) || m.BindingSHA256 != digest(raw) || !bindingID.MatchString(b.ID) ||
		b.Project != project || b.Branch != rule.branch || b.Visibility != rule.visibility ||
		len(b.Owner) > 39 || !ownerID.MatchString(b.Owner) || b.Remote != "https://github.com/"+b.Owner+"/"+project+".git" ||
		!coreID.MatchString(b.Machine) || !coreID.MatchString(b.TerminalMachine) || strings.EqualFold(b.Machine, b.TerminalMachine) ||
		strings.EqualFold(b.TerminalMachine, "local") || strings.EqualFold(b.TerminalMachine, "localhost") ||
		!release.SHA.MatchString(b.LastVerified) || !release.SHA.MatchString(m.Candidate) || m.Candidate == b.LastVerified ||
		!journalID.MatchString(m.Task) || !journalID.MatchString(m.Attempt) || !validDigest(m.L1SHA256) || !validDigest(m.ActivationKey) ||
		!clean(b.Repo) || under(b.Repo, root) || under(root, b.Repo) || !rule.validPins(m.Probe) {
		return nil, book.ErrDenied
	}
	real, err := filepath.EvalSymlinks(b.Repo)
	st, statErr := os.Stat(b.Repo)
	if err != nil || real != b.Repo || statErr != nil || !st.IsDir() ||
		len(b.Artifacts) != len(m.Artifacts) || m.Primary == m.Revision || m.Artifacts[m.Primary] == "" ||
		b.Artifacts[m.Revision] != digest([]byte(b.LastVerified+"\n")) || m.Artifacts[m.Revision] != digest([]byte(m.Candidate+"\n")) {
		return nil, book.ErrDenied
	}
	for path, hash := range b.Artifacts {
		if !clean(path) || under(b.Repo, path) || under(root, path) || !validDigest(hash) || !validDigest(m.Artifacts[path]) {
			return nil, book.ErrDenied
		}
	}
	if !h.safeTargets() || !h.tools(b.SHA256, "askpass", "ci", "deploy", "smoke", "rollback") || !h.tools(m.Tools, "observe", "checks", rule.name) {
		return nil, book.ErrDenied
	}
	h.run = h.command
	return h, nil
}

func (h *hook) tools(pins map[string]string, names ...string) bool {
	if len(pins) != len(names) {
		return false
	}
	for _, name := range names {
		if !validDigest(pins[name]) || !pinned(filepath.Join(h.dir, name), pins[name], 0700) {
			return false
		}
	}
	return true
}

func (h *hook) unchanged() bool {
	return protectedTree(h.dir) && digest(privateJSON(h.dir, "binding.json")) == h.site.BindingSHA256 &&
		digest(privateJSON(h.dir, "site.json")) == h.digest
}

// A partial deploy may need different bytes restored, but it must not turn
// any approved destination into a link, device or other unsafe write target.
func (h *hook) safeTargets() bool {
	for path := range h.site.Artifacts {
		f, err := openFile(path, 0)
		if err != nil {
			return false
		}
		f.Close()
	}
	return true
}

func (h *hook) artifacts(sha string) map[string]string {
	switch sha {
	case h.site.Candidate:
		return h.site.Artifacts
	case h.base.LastVerified:
		return h.base.Artifacts
	}
	return nil
}

func (h *hook) installed(sha string) bool {
	pins := h.artifacts(sha)
	for path, hash := range pins {
		if !pinned(path, hash, 0) {
			return false
		}
	}
	// The revision file is itself an approved artifact, with exactly one
	// possible byte representation for this SHA. Never trust a marker alone.
	return len(pins) > 0 && pins[h.site.Revision] == digest([]byte(sha+"\n"))
}

type bounded struct{ buf bytes.Buffer }

func (b *bounded) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > limit {
		return 0, book.ErrDenied
	}
	return b.buf.Write(p)
}

func (h *hook) command(ctx context.Context, name string, args ...string) ([]byte, error) {
	if (name != "observe" && name != "checks" && name != h.rule.name) || ctx.Err() != nil || !h.unchanged() {
		return nil, book.ErrDenied
	}
	f, err := openFile(filepath.Join(h.dir, name), 0700)
	if err != nil {
		return nil, book.ErrDenied
	}
	defer f.Close()
	var magic [4]byte
	if _, err := f.ReadAt(magic[:], 0); err != nil || string(magic[:]) != "\x7fELF" || !matches(f, h.site.Tools[name]) {
		return nil, book.ErrDenied
	}
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3", args...)
	cmd.Args[0], cmd.ExtraFiles = name, []*os.File{f}
	cmd.Dir, cmd.Env = h.dir, []string{}
	// Stay in the controller's kill group. No stdin, inherited credentials,
	// shell, PATH search, checkout scripts or forwarding of diagnostics.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	var stdout, stderr bounded
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &stdout, &stderr, time.Second
	if cmd.Run() != nil || ctx.Err() != nil || stdout.buf.Len()+stderr.buf.Len() > limit {
		return nil, book.ErrDenied
	}
	return stdout.buf.Bytes(), nil
}

func serve(ctx context.Context, home, exe string, args []string, out io.Writer) bool {
	if len(args) != 2 || !release.SHA.MatchString(args[1]) {
		return false
	}
	stage := filepath.Base(exe)
	h, err := load(home, filepath.Dir(exe))
	if err != nil || !h.execute(ctx, stage, args[0], args[1]) {
		return false
	}
	_, err = io.WriteString(out, args[1]+"\n")
	return err == nil
}

func main() {
	// hooks.run deliberately supplies no HOME. Use the service account, not
	// an environment override, argv[0] alias, or caller-selected directory.
	u, userErr := user.Current()
	exe, exeErr := os.Executable()
	dir, dirErr := os.Getwd()
	running, runErr := os.Stat("/proc/self/exe")
	installed, statErr := os.Lstat(exe)
	if userErr != nil || exeErr != nil || dirErr != nil || dir != filepath.Dir(exe) || os.Args[0] != exe ||
		runErr != nil || statErr != nil || !os.SameFile(running, installed) || !serve(context.Background(), u.HomeDir, exe, os.Args[1:], os.Stdout) {
		os.Exit(1)
	}
}
