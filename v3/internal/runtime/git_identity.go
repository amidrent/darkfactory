package runtime

import (
	"cmp"
	"context"
	"df3/internal/fault"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

func validGitIdentityValue(v string) bool {
	return strings.TrimSpace(v) != "" && strings.IndexFunc(v, unicode.IsControl) < 0
}

func resolveGitIdentity(repoDir string) map[string]string {
	return resolveGitIdentityCtx(context.Background(), repoDir)
}

func resolveGitIdentityCtx(parent context.Context, repoDir string) map[string]string {
	env := make(map[string]string, 4)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		if v := os.Getenv(k); validGitIdentityValue(v) {
			env[k] = v
		}
	}
	if len(env) == 4 {
		return env
	}
	if parent == nil {
		parent = context.Background()
	}

	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	raw, err := gitIdentityConfig(ctx, repoDir)
	// Exit 1 just means no matches. A missing or broken tree must not hide the host config.
	var f *fault.Fault
	if exit, ok := err.(*exec.ExitError); err != nil && repoDir != "" && parent.Err() == nil && !errors.As(err, &f) && (!ok || exit.ExitCode() != 1) {
		raw, err = gitIdentityConfig(ctx, "")
	}
	name, email := "Factory", "factory@localhost"
	if err == nil {
		// Git emits global before local, as key LF value NUL. Keep the last valid
		// value per key, including when a local override is empty or malformed.
		for record := range strings.SplitSeq(string(raw), "\x00") {
			key, value, _ := strings.Cut(record, "\n")
			if !validGitIdentityValue(value) {
				continue
			}
			switch key {
			case "user.name":
				name = value
			case "user.email":
				email = value
			}
		}
	}
	for _, role := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		env[role+"_NAME"] = cmp.Or(env[role+"_NAME"], name)
		env[role+"_EMAIL"] = cmp.Or(env[role+"_EMAIL"], email)
	}
	return env
}

// Read only identity keys under the controller's exec perimeter. Do not call
// gitCommand here: it needs this identity and deliberately disables host config.
func gitIdentityConfig(ctx context.Context, dir string) ([]byte, error) {
	args := []string{
		"--no-pager", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
		"-c", "protocol.allow=never", "config", "--null",
	}
	if dir == "" {
		dir = "/" // Never discover the controller's own repository.
		args = append(args, "--global", "--includes")
	}
	c := exec.CommandContext(ctx, gitBinary, append(args, "--get-regexp", `^user\.(name|email)$`)...)
	c.Dir = dir
	c.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS="}
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL"} {
		if v, ok := os.LookupEnv(k); ok {
			c.Env = append(c.Env, k+"="+v)
		}
	}
	return gitOutput(c)
}
