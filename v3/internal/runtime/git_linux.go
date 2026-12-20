package runtime

import (
	"bytes"
	"context"
	"df3/internal/fault"
	"os"
	"os/exec"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Agents keep their normal tools. Controller operations must never invoke
// repository-selected executables (filters, merge drivers, hooks or signers).
// A per-child allowlist also covers configuration changes during a Git read.
const gitBinary = "/usr/bin/git"

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	options := []string{
		"--no-pager", "--no-replace-objects",
		"-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never",
		"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		"-c", "core.quotePath=false", "-c", "color.ui=false",
		"-c", "log.showSignature=false", "-c", "commit.gpgsign=false",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false",
		"-c", "submodule.recurse=false", "-c", "fetch.recurseSubmodules=false",
	}
	c := exec.CommandContext(ctx, gitBinary, append(options, args...)...)
	c.Dir = dir
	c.Env = []string{
		"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ASKPASS=",
	}
	for key, value := range resolveGitIdentityCtx(ctx, dir) {
		c.Env = append(c.Env, key+"="+value)
	}
	return c
}

func restrictGitExec() error {
	// Only request the original filesystem field of the Landlock ABI.
	access := uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE)
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&access)), unsafe.Sizeof(access), 0)
	if errno != 0 {
		return errno
	}
	defer unix.Close(int(fd))
	for _, binary := range []string{gitBinary, "/usr/lib/git-core/git", "/lib64/ld-linux-x86-64.so.2", "/lib/ld-linux-aarch64.so.1"} {
		path, err := unix.Open(binary, unix.O_PATH|unix.O_CLOEXEC, 0)
		if os.IsNotExist(err) && binary != gitBinary {
			continue
		}
		if err != nil {
			return err
		}
		attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(path)}
		_, _, errno = unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&attr)), 0, 0, 0)
		unix.Close(path)
		if errno != 0 {
			return errno
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if _, _, errno = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

func startGit(c *exec.Cmd) error {
	started := make(chan error, 1)
	go func() {
		// The kernel policy is thread-local and inherited across fork/exec.
		// Exit locked so Go retires this thread instead of reusing it.
		runtime.LockOSThread()
		if err := restrictGitExec(); err != nil {
			started <- fault.New("GIT_PERIMETER", "The controller requires Linux Landlock and system Git at /usr/bin/git")
			return
		}
		started <- c.Start()
	}()
	return <-started
}

func gitOutput(c *exec.Cmd) ([]byte, error) {
	var out bytes.Buffer
	c.Stdout = &out
	if err := startGit(c); err != nil {
		return nil, err
	}
	err := c.Wait()
	return out.Bytes(), err
}
