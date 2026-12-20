package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// All managed names below an opened directory are single components. File.Name
// is for diagnostics/test hooks only, never for reopening an object by path.
type directory struct {
	*os.File
	cfg     *Config
	managed bool
}

const dirFlags = syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_RDONLY

func component(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsRune(name, '/')
}

func (c *Config) openDir(path string, create, private bool) (*directory, error) {
	if !filepath.IsAbs(path) || path != filepath.Clean(path) || path == "/" {
		return nil, errUnsafe
	}
	fd, err := syscall.Open("/", dirFlags, 0)
	if err != nil {
		return nil, err
	}
	d := &directory{os.NewFile(uintptr(fd), "/"), c, false}
	parts := strings.Split(path[1:], "/")
	for i, name := range parts {
		next, err := d.child(name, create, private && i == len(parts)-1)
		d.Close()
		if err != nil {
			return nil, err
		}
		d = next
	}
	return d, nil
}

func (d *directory) child(name string, create, private bool) (*directory, error) {
	if !component(name) || (d.managed && !d.private()) {
		return nil, errUnsafe
	}
	fd, err := syscall.Openat(int(d.Fd()), name, dirFlags, 0)
	if create && errors.Is(err, syscall.ENOENT) {
		if err = d.mkdir(name); err != nil {
			return nil, err
		}
		private = true
		fd, err = syscall.Openat(int(d.Fd()), name, dirFlags, 0)
	}
	if err != nil {
		return nil, err
	}
	child := &directory{os.NewFile(uintptr(fd), filepath.Join(d.Name(), name)), d.cfg, private}
	if private && !child.private() {
		child.Close()
		return nil, errUnsafe
	}
	return child, nil
}

func (d *directory) mkdir(name string) error {
	if err := syscall.Mkdirat(int(d.Fd()), name, 0700); err != nil && err != syscall.EEXIST {
		return err
	}
	return d.cfg.sync(d.File)
}

func (d *directory) private() bool {
	var st syscall.Stat_t
	return syscall.Fstat(int(d.Fd()), &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFDIR &&
		st.Mode&0777 == 0700 && st.Uid == uint32(os.Geteuid())
}

func (c *Config) sync(f *os.File) error {
	if err := c.event("fsync", f.Name()); err != nil {
		return err
	}
	return f.Sync()
}

// O_NONBLOCK prevents a substituted FIFO from hanging the process before fstat.
// Never open with O_TRUNC: even a rejected hardlink must remain byte-identical.
func (d *directory) open(name string, flags int) (*os.File, error) {
	if !component(name) || (d.managed && !d.private()) {
		return nil, errUnsafe
	}
	flags |= syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK | syscall.O_NOCTTY
	fd, err := syscall.Openat(int(d.Fd()), name, flags, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(d.Name(), name))
	if _, err := stat(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type identity struct {
	dev, ino    uint64
	size, mtime int64
}

var errUnlinked = errors.New("file replaced during inspection")

func stat(f *os.File) (identity, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return identity{}, err
	}
	if st.Nlink == 0 {
		return identity{}, errUnlinked
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 ||
		st.Mode&0777 != 0600 || st.Uid != uint32(os.Geteuid()) {
		return identity{}, errUnsafe
	}
	return identity{st.Dev, st.Ino, st.Size, st.Mtim.Nano()}, nil
}

func (d *directory) checkOptional(names ...string) error {
	for _, name := range names {
		_, err := d.inspect(name, false)
		if err != nil && !errors.Is(err, syscall.ENOENT) {
			return err
		}
	}
	return nil
}

func (d *directory) lock(name string) (*os.File, error) {
	f, err := d.open(name, syscall.O_RDWR|syscall.O_CREAT|syscall.O_EXCL)
	created := err == nil
	if errors.Is(err, syscall.EEXIST) {
		f, err = d.open(name, syscall.O_RDWR)
	}
	if err != nil {
		return nil, err
	}
	if created {
		err = d.cfg.sync(d.File)
	}
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	if err == nil {
		err = d.verifyName(name, f)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil // Closing the fd also releases flock.
}

func (d *directory) verifyName(name string, f *os.File) error {
	live, err := d.open(name, syscall.O_RDONLY)
	if err != nil {
		return err
	}
	defer live.Close()
	a, err := stat(f)
	if err != nil {
		return err
	}
	b, err := stat(live)
	if err != nil || a != b {
		return errUnsafe
	}
	return nil
}

func digest(data string) string {
	h := sha256.Sum256([]byte(data))
	return hex.EncodeToString(h[:])
}

// A zero version denotes absence, distinct from a present, empty file.
type version struct {
	identity
	hash string
}

type snapshot struct {
	version
	data string
}

func (d *directory) read(name string) (snapshot, error) {
	return d.inspect(name, true)
}

// Another writer can atomically replace the name during unlocked preflight.
// Discard unlinked fds, never relax nlink checks or retry a mutating open.
func (d *directory) inspect(name string, contents bool) (snapshot, error) {
	for range 4 {
		var s snapshot
		f, err := d.open(name, syscall.O_RDONLY)
		if err == nil {
			if contents {
				s, err = readFile(f)
			} else {
				s.identity, err = stat(f)
			}
			f.Close()
		}
		if err != errUnlinked {
			return s, err
		}
	}
	return snapshot{}, errUnsafe
}

func readFile(f *os.File) (snapshot, error) {
	before, err := stat(f)
	if err != nil {
		return snapshot{}, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return snapshot{}, err
	}
	after, err := stat(f)
	if err != nil {
		return snapshot{}, err
	}
	if before != after || int64(len(data)) != after.size {
		return snapshot{}, errConcurrent
	}
	s := string(data)
	return snapshot{version{after, digest(s)}, s}, nil
}

func (d *directory) optional(name string) (snapshot, error) {
	s, err := d.read(name)
	if errors.Is(err, syscall.ENOENT) {
		return snapshot{}, nil
	}
	return s, err
}

func (d *directory) compare(name string, want version) error {
	if !d.private() {
		return errUnsafe
	}
	current, err := d.optional(name)
	if err != nil {
		return err
	}
	if current.version != want {
		if name != sourceName {
			return errUnsafe
		}
		return errConcurrent
	}
	return nil
}

func (d *directory) remove(name string, want version) error {
	if err := d.compare(name, want); err != nil {
		return err
	}
	if err := syscall.Unlinkat(int(d.Fd()), name); err != nil {
		return err
	}
	return d.cfg.sync(d.File)
}

func (d *directory) writeSync(f *os.File, data string) error {
	if _, err := f.WriteString(data); err != nil {
		return err
	}
	return d.cfg.sync(f)
}

// Immutable backups use O_EXCL. For append-only destinations, confirm the
// opened file is still the version inspected before committing any bytes.
func (d *directory) appendSync(name string, before version, data string) error {
	flags := syscall.O_RDWR | syscall.O_APPEND
	if before.hash == "" {
		flags |= syscall.O_CREAT | syscall.O_EXCL
	}
	f, err := d.open(name, flags)
	if err != nil {
		return err
	}
	defer f.Close()
	if before.hash != "" {
		cur, err := readFile(f)
		if err != nil || cur.version != before {
			return errUnsafe
		}
	}
	if err := d.writeSync(f, data); err != nil {
		return err
	}
	if err := d.verifyName(name, f); err != nil {
		return err
	}
	return d.cfg.sync(d.File)
}

func (d *directory) discardTemp(name string, f *os.File) error {
	if err := d.verifyName(name, f); err != nil {
		return err
	}
	if err := syscall.Unlinkat(int(d.Fd()), name); err != nil {
		return err
	}
	return d.cfg.sync(d.File)
}

// Write, fsync, verify the exclusive temp, then CAS the live name immediately
// before renameat. Never clean up a temp that no longer belongs to this run.
func (d *directory) replace(name, id string, before version, data string) (err error) {
	tmp := name + ".tmp." + id
	f, err := d.open(tmp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL)
	if err != nil {
		return err
	}
	defer f.Close()
	swapped := false
	defer func() {
		if !swapped {
			if e := d.discardTemp(tmp, f); e != nil {
				err = e
			}
		}
	}()
	if err = d.stage(f, name, tmp, data); err != nil {
		return err
	}
	if err = d.compare(name, before); err != nil {
		return err
	}
	if err = syscall.Renameat(int(d.Fd()), tmp, int(d.Fd()), name); err != nil {
		return err
	}
	swapped = true
	return d.cfg.sync(d.File)
}

func (d *directory) stage(f *os.File, name, tmp, data string) error {
	if err := d.writeSync(f, data); err != nil {
		return err
	}
	if err := d.cfg.event("before_rename", filepath.Join(d.Name(), name)); err != nil {
		return err
	}
	if err := d.verifyName(tmp, f); err != nil {
		return err
	}
	check, err := d.read(tmp)
	if err != nil || check.data != data {
		return errUnsafe
	}
	return nil
}
