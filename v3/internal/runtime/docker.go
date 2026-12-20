package runtime

import (
	"bytes"
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Go executes its compiled test binary; do not grant exec to ordinary tmpfs.
func checkScratch(j Job) []string {
	if j.Role == "check" && len(j.Args) > 0 && (j.Args[0] == "go" || j.Args[0] == "command") {
		return []string{"--tmpfs", "/run/df3-go:rw,nosuid,nodev,exec,size=2048m", "-e", "GOTMPDIR=/run/df3-go"}
	}
	return nil
}
func dockerCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	if os.Getenv("DOCKER_HOST") == "" {
		rt := os.Getenv("XDG_RUNTIME_DIR")
		if rt == "" {
			rt = fmt.Sprintf("/run/user/%d", os.Getuid())
		}
		sock := filepath.Join(rt, "docker.sock")
		if st, err := os.Stat(sock); err == nil && st.Mode()&os.ModeSocket != 0 {
			cmd.Env = append(os.Environ(), "DOCKER_HOST=unix://"+sock)
		}
	}
	return cmd
}

func docker(ctx context.Context, t ticket) (*exec.Cmd, error) {
	if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(t.Image) || t.ExternalIsolation {
		return nil, fault.New("SANDBOX_IMAGE", "Use a pinned local image ID and native isolation")
	}
	info, e := dockerCommand(ctx, "info", "--format", "{{json .SecurityOptions}}").Output()
	if e != nil || !bytes.Contains(info, []byte(`"name=rootless"`)) {
		return nil, fault.New("SANDBOX_DOCKER", "Verify rootless Docker access and the user socket")
	}
	j := t.Job
	args := []string{"run", "--rm", "--name", "df-" + t.Nonce, "--label", "df.run=" + t.Nonce, "--init", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=256", "--tmpfs", "/tmp:rw,nosuid,nodev,noexec,size=2048m", "-i", "--workdir=/work", "-e", "HOME=/tmp", "--entrypoint=/usr/bin/timeout"}
	args = append(args, checkScratch(j)...)
	cmd := []string{"/driver", j.Seat.Provider, j.Seat.Model, j.Role, j.Effort}
	mounts := map[string]string{"/work": j.Tree}
	if t.Tools != "" {
		st, err := os.Stat(t.Tools)
		if err != nil || !st.IsDir() || !filepath.IsAbs(t.Tools) || strings.ContainsAny(t.Tools, "\n,\r") {
			return nil, fault.New("SANDBOX_TOOLS", "Verify configured tools directory exists and is an absolute path")
		}
		mounts["/tools"] = t.Tools
		args = append(args, "-e", "PATH=/tools/bin:/tools/go/bin:/tools/node/bin:/usr/local/bin:/usr/bin:/bin")
		if info, err := os.Stat(filepath.Join(t.Tools, "go")); err == nil && info.IsDir() {
			args = append(args, "-e", "GOROOT=/tools/go")
		}
		if info, err := os.Stat(filepath.Join(t.Tools, "gomodcache")); err == nil && info.IsDir() {
			args = append(args, "-e", "GOMODCACHE=/tools/gomodcache")
		}
		if info, err := os.Stat(filepath.Join(t.Tools, "python")); err == nil && info.IsDir() {
			args = append(args, "-e", "PYTHONPATH=/tools/python")
		}
	}
	if j.Role == "check" {
		args = append(args,
			"-e", "GOCACHE=/tmp/gocache",
			"-e", "GOPATH=/tmp/gopath",
			"-e", "GOPROXY=off",
			"-e", "PYTHONDONTWRITEBYTECODE=1",
			"-e", "npm_config_cache=/tmp/npm-cache",
			"-e", "npm_config_offline=true",
			"-e", "UV_CACHE_DIR=/tmp/uv-cache",
		)
		bin, e := os.Executable()
		if e != nil || len(j.Args) == 0 {
			return nil, book.ErrDenied
		}
		mounts["/df3"] = bin
		if j.Artifacts != "" {
			if strings.ContainsAny(j.Artifacts, ",\n") || os.Mkdir(j.Artifacts, 0700) != nil {
				return nil, fault.New("L3_DIRECTORY", "Check writable artifact root and unique check ID")
			}
			args = append(args, "--mount", "type=bind,src="+j.Artifacts+",dst=/artifacts", "-e", "DF_ARTIFACTS=/artifacts", "-e", "DF3_ARTIFACTS=/artifacts")
		}
		cmd = append([]string{"/df3", "file-check", j.ID, j.SHA}, j.Args...)
	} else {
		mounts["/driver"] = t.Runner
		if t.Socket != "" {
			mounts["/provider.sock"] = t.Socket
		}
	}
	for _, target := range slices.Sorted(maps.Keys(mounts)) {
		src := mounts[target]
		if strings.ContainsAny(src, "\n,\r") {
			return nil, book.ErrDenied
		}
		args = append(args, "--mount", "type=bind,src="+src+",dst="+target+",readonly")
	}
	args = append(args, t.Image, fmt.Sprint(max(1, int(t.Wall.Seconds()))))
	args = append(args, cmd...)
	return dockerCommand(ctx, args...), nil
}

// Resolve the sandbox init PID rather than attributing the Docker CLI to a run.
func containerPID(t ticket) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := dockerCommand(ctx, "inspect", "--type=container", "--format", `{{index .Config.Labels "df.run"}} {{.State.Pid}}`, "df-"+t.Nonce).Output()
	parts := strings.Fields(string(out))
	if err != nil || len(parts) != 2 || parts[0] != t.Nonce {
		return ""
	}
	pid, e := strconv.Atoi(parts[1])
	if e != nil || pid <= 1 {
		return ""
	}
	return parts[1]
}

// seedGoCache copies an optional read-only pre-warmed stdlib Go build cache from
// /tools/gocache into the container's ephemeral /tmp/gocache so offline L1 checks
// do not recompile the entire Go standard library from scratch on every run.
func seedGoCache() {
	dst := os.Getenv("GOCACHE")
	if dst == "" || !strings.HasPrefix(dst, "/tmp/") {
		return
	}
	if _, err := os.Stat(dst); err == nil {
		return
	}
	if st, err := os.Stat("/tools/gocache"); err != nil || !st.IsDir() {
		return
	}
	_ = os.CopyFS(dst, os.DirFS("/tools/gocache"))
}

// FileCheck measures the per-file runner or the enrolled site command inside the image.
func FileCheck(args []string, w io.Writer) error {
	if len(args) < 4 {
		return book.ErrDenied
	}
	switch args[2] {
	case "node", "go", "pytest", "playwright":
	case "command":
		if len(args) != 4 {
			return book.ErrDenied
		}
	default:
		return book.ErrDenied
	}
	if args[2] == "go" || args[2] == "command" {
		seedGoCache()
	}
	cmd := exec.Command(args[2], args[3:]...)
	var buf capBuffer
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	if args[2] == "command" {
		cmd = exec.Command("/bin/bash", "-e", "-o", "pipefail", "-c", args[3])
		cmd.Stdout = &buf
		cmd.Stderr = &buf
	}
	var report *os.File
	if args[2] == "pytest" {
		var e error
		report, e = os.CreateTemp("", "df3-junit-")
		if e != nil {
			return e
		}
		defer os.Remove(report.Name())
		defer report.Close()
		cmd.ExtraFiles = []*os.File{report}
	}
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		return err
	}
	out := buf.Bytes()
	if report != nil {
		report.Seek(0, 0)
		var e error
		out, e = io.ReadAll(io.LimitReader(report, 8<<20+1))
		if e != nil {
			return e
		}
	}
	if len(out) > 8<<20 {
		return book.ErrDenied
	}
	u := cmd.ProcessState
	return json.NewEncoder(w).Encode(Result{ID: args[0], SHA: args[1], Verdict: "DONE", Output: string(out), Exit: u.ExitCode(), CPU: (u.UserTime() + u.SystemTime()).Milliseconds(), MiB: (u.SysUsage().(*syscall.Rusage).Maxrss + 1023) / 1024})
}
