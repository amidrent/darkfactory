package runtime

import (
	"bufio"
	"bytes"
	"context"
	"df3/internal/fault"
	"df3/internal/strict"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Use the same terminal.run operation as hc run --bg. The RPC carries the
// per-terminal environment without exposing receipt capabilities in argv.
func coreCommand(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, "hc", args...)
	for _, k := range []string{"PATH", "HOME", "LANG", "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "HC_SESSION", "HC_SCOPE", "HC_CONTEXT", "HERDR_CONTEXT", "TERM"} {
		if v, ok := os.LookupEnv(k); ok {
			c.Env = append(c.Env, k+"="+v)
		}
	}
	return c
}
func coreRPC(ctx context.Context, method string, params map[string]any, result any) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var in bytes.Buffer
	for i, request := range []struct {
		method string
		params map[string]any
	}{{"hello", map[string]any{"generation": 1}}, {method, params}} {
		if err := json.NewEncoder(&in).Encode(map[string]any{"jsonrpc": "2.0", "id": i + 1, "method": request.method, "params": request.params}); err != nil {
			return err
		}
	}
	c := coreCommand(ctx, "connect")
	write, err := c.StdinPipe()
	if err != nil {
		return err
	}
	read, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return fault.New("HERDR_CONNECT", "Verify hc is installed and the enrolled Core is available")
	}
	defer func() { write.Close(); cancel(); _ = c.Wait() }()
	if _, err = in.WriteTo(write); err != nil {
		return fault.New("HERDR_CONNECT", "Failed to send the request to Herdr Core")
	}
	scan := bufio.NewScanner(read)
	scan.Buffer(make([]byte, 8192), 2<<20)
	for scan.Scan() {
		line := scan.Bytes()
		var response struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Data struct{ Kind string } }
		}
		if len(line) == 0 || strict.Decode(line, &response) != nil {
			continue
		}
		if response.Error != nil {
			switch response.Error.Data.Kind {
			case "machine_unknown", "unreachable", "unavailable":
				return fault.New("HERDR_MACHINE", "Connect the enrolled CLI host and check its Core")
			case "spawn_failed":
				return fault.New("HERDR_SPAWN", "Check native CLI installation, PATH and the shared worktree mount")
			default:
				return fault.New("HERDR_RPC", "Core rejected "+method+". Verify session, machine and client version")
			}
		}
		if response.ID == 2 && strict.Decode(response.Result, result) == nil {
			return nil
		}
	}
	return fault.New("HERDR_PROTOCOL", "Missing acknowledgement for "+method)
}

// Probe names only on the target Core. Empty all inherited values except
// terminal/runtime basics. Controller secrets never enter the client request.
func launchEnv(ctx context.Context, cfg Interactive, j Job, socket string) (map[string]string, error) {
	query := map[string]any{"argv": []string{"/bin/bash", "--noprofile", "--norc", "-c", "compgen -e; printf '%s\\n' \"$PATH\""}, "cwd": j.Tree, "timeout": 5}
	if cfg.Machine != "" {
		query["on"] = cfg.Machine
	}
	var p struct {
		Code      *int
		Stdout    []byte
		Truncated bool
	}
	if err := coreRPC(ctx, "machine.exec", query, &p); err != nil {
		return nil, err
	}
	if p.Code == nil || *p.Code != 0 || p.Truncated || !bytes.HasSuffix(p.Stdout, []byte("\n")) {
		return nil, fault.New("HERDR_ENV", "Verify Bash and the task directory on the CLI host")
	}
	lines := strings.Split(strings.TrimSuffix(string(p.Stdout), "\n"), "\n")
	env := map[string]string{}
	for _, k := range lines[:len(lines)-1] {
		switch k {
		case "USER", "LOGNAME", "SHELL", "TERM", "LANG", "LC_ALL", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "HC_SESSION", "HC_SCOPE", "HC_TERMINAL", "TERM_PROGRAM", "TERM_PROGRAM_VERSION", "COLORTERM", "PWD", "SHLVL", "_":
		default:
			if k != "" && !strings.Contains(k, "=") {
				env[k] = ""
			}
		}
	}
	path := lines[len(lines)-1]
	if cfg.PiCodexBin != "" && filepath.IsAbs(cfg.PiCodexBin) {
		path = filepath.Dir(cfg.PiCodexBin) + ":" + path
	}
	if cfg.PiRunnerBin != "" && filepath.IsAbs(cfg.PiRunnerBin) {
		path = filepath.Dir(cfg.PiRunnerBin) + ":" + path
	}
	if cfg.Bin != "" {
		path = filepath.Dir(cfg.Bin) + ":" + path
	}
	env["PATH"] = path
	env["HOME"] = cfg.Home
	// Never inherit a producer enrollment or another terminal's correlation.
	// The controller sets only the public tag, after durable discovery.
	env["DF_USAGE_DIR"], env["DF_USAGE_KEYS_FD"], env["DF_USAGE_CHANNEL"] = "", "", ""
	env["DF_RUN_ID"] = j.ID
	env["DF_RUN_RECEIPT"] = socket
	env["DF_BASE_SHA"] = j.SHA
	if j.CompareBaseSHA != "" {
		env["DF_COMPARE_BASE_SHA"] = j.CompareBaseSHA
	}
	env["DF_BASE_BRANCH"] = j.BaseBranch
	env["DF3_RUN_ID"] = j.ID
	env["DF3_RUN_RECEIPT"] = socket
	env["DF3_BASE_SHA"] = j.SHA
	env["DF3_BASE_BRANCH"] = j.BaseBranch
	catalogRoot, _, configured, err := ResolveVerifiedCatalog()
	if err != nil {
		return nil, err
	}
	if configured {
		env["AGENT_CATALOG_ROOT"] = catalogRoot
	} else {
		delete(env, "AGENT_CATALOG_ROOT")
	}
	env["GIT_ASKPASS"] = ""
	env["GIT_CONFIG_NOSYSTEM"] = "1"
	env["GIT_CONFIG_GLOBAL"] = "/dev/null"
	env["GIT_TERMINAL_PROMPT"] = "0"
	env["GIT_NO_REPLACE_OBJECTS"] = "1"
	maps.Copy(env, resolveGitIdentity(j.Tree))
	env["GIT_CONFIG_COUNT"] = "4"
	env["GIT_CONFIG_KEY_0"], env["GIT_CONFIG_VALUE_0"] = "credential.helper", ""
	env["GIT_CONFIG_KEY_1"], env["GIT_CONFIG_VALUE_1"] = "push.default", "nothing"
	env["GIT_CONFIG_KEY_2"], env["GIT_CONFIG_VALUE_2"] = "core.hooksPath", "/dev/null"
	env["GIT_CONFIG_KEY_3"], env["GIT_CONFIG_VALUE_3"] = "protocol.allow", "never"
	return env, nil
}

func (t ticket) command(env map[string]string) map[string]any {
	l := t.Terminal
	if l.catalogRelease != "" {
		// Reject a current switch between prompt construction and the RO bind.
		env["DF_CATALOG_RELEASE"] = l.catalogRelease
	}
	params := map[string]any{"cwd": l.Dir, "argv": l.Argv, "env": env, "name": t.Job.ID, "no_parent": true, "no_notify": true, "labels": t.labels(), "keep": true}
	if l.Machine != "" {
		params["on"] = l.Machine
	}
	return params
}
