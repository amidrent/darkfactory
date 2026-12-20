package runtime

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the controller and the standalone bwrap runner with the same inputs.
type gitIdentityCase struct {
	name                string
	global              bool
	repoName, repoEmail string
	env                 []string
	want                string // author name | email | committer name | email
}

func gitIdentityCases() []gitIdentityCase {
	const host = "Test Dev|test-dev@localhost|Test Dev|test-dev@localhost"
	const fallback = "Factory|factory@localhost|Factory|factory@localhost"
	return []gitIdentityCase{
		{name: "host", global: true, want: host},
		{name: "repo", global: true, repoName: "Repo Author", repoEmail: "repo@localhost",
			want: "Repo Author|repo@localhost|Repo Author|repo@localhost"},
		{name: "explicit", global: true, repoName: "Repo Author", repoEmail: "repo@localhost",
			env: []string{"GIT_AUTHOR_NAME=Test Author", "GIT_AUTHOR_EMAIL=author@localhost",
				"GIT_COMMITTER_NAME=Test Committer", "GIT_COMMITTER_EMAIL=commit@localhost"},
			want: "Test Author|author@localhost|Test Committer|commit@localhost"},
		{name: "independent_fields", global: true, repoName: "Repo Author",
			env:  []string{"GIT_AUTHOR_NAME=Test Author", "GIT_AUTHOR_EMAIL=", "GIT_COMMITTER_EMAIL=commit@localhost"},
			want: "Test Author|test-dev@localhost|Repo Author|commit@localhost"},
		{name: "reject_controls", global: true, repoName: "Invalid\n",
			env: []string{"GIT_AUTHOR_NAME=Bad\rName", "GIT_COMMITTER_EMAIL=bad\n"}, want: host},
		{name: "reject_c1_controls", global: true, repoName: "Bad\xc2\x85Name",
			env: []string{"GIT_AUTHOR_NAME=Dev\xc2\x9b[31m", "LC_ALL=C"}, want: host},
		{name: "utf8_name_allowed", global: true, repoName: "Andr\u00e9",
			want: "Andr\u00e9|test-dev@localhost|Andr\u00e9|test-dev@localhost"},
		{name: "global_disabled", global: true, env: []string{"GIT_CONFIG_GLOBAL=/dev/null"}, want: fallback},
		{name: "fallback", want: fallback},
	}
}

func (tc gitIdentityCase) setup(t *testing.T) (dir, base, home string) {
	t.Helper()
	for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(key, "")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, base = repo(t)
	for k, v := range map[string]string{"user.name": tc.repoName, "user.email": tc.repoEmail} {
		if v != "" {
			if _, err := Git(dir, "config", "--local", k, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	home = t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Unsetenv("GIT_CONFIG_GLOBAL"); err != nil { // restored by t.Setenv above
		t.Fatal(err)
	}
	if tc.global {
		if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\nname = Test Dev\nemail = test-dev@localhost\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, base, home
}

func TestGitCommandAndLaunchEnvGitIdentity(t *testing.T) {
	setupLaunchEnvHC(t)
	t.Setenv("AGENT_CATALOG_ROOT", "")
	for _, tc := range gitIdentityCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, _ := tc.setup(t)
			for _, entry := range tc.env {
				k, v, _ := strings.Cut(entry, "=")
				t.Setenv(k, v)
			}
			env, err := launchEnv(t.Context(), Interactive{Home: t.TempDir()}, Job{Tree: dir}, "")
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join([]string{env["GIT_AUTHOR_NAME"], env["GIT_AUTHOR_EMAIL"], env["GIT_COMMITTER_NAME"], env["GIT_COMMITTER_EMAIL"]}, "|")
			if got != tc.want || env["GIT_CONFIG_GLOBAL"] != "/dev/null" {
				t.Errorf("launchEnv: got %q, want %q with global config disabled", got, tc.want)
			}
			if _, err := Git(dir, "commit", "--allow-empty", "-m", "identity probe"); err != nil {
				t.Fatal(err)
			}
			got, err = Git(dir, "log", "-1", "--format=%an|%ae|%cn|%ce")
			if err != nil || got != tc.want {
				t.Errorf("gitCommand commit: got %q, want %q, err=%v", got, tc.want, err)
			}
		})
	}
}

func TestGitIdentityGlobalSourcesWithoutTree(t *testing.T) {
	dir, _, home := (gitIdentityCase{repoName: "Unrelated Repo"}).setup(t)
	t.Chdir(dir)
	// Neither the controller's own repository nor ambient Git config injections
	// should win when the target tree is absent.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "Unrelated Override")
	xdg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "git")
	if err := os.Mkdir(xdg, 0700); err != nil {
		t.Fatal(err)
	}
	check := func(path, want string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("[user]\nname = "+want+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, tree := range []string{"", filepath.Join(home, "missing"), home} {
			if got := resolveGitIdentity(tree)["GIT_COMMITTER_NAME"]; got != want {
				t.Errorf("tree=%q: got %q, want %q", tree, got, want)
			}
		}
	}
	check(filepath.Join(xdg, "config"), "XDG Dev")
	override := filepath.Join(home, "override")
	t.Setenv("GIT_CONFIG_GLOBAL", override)
	check(override, "Global Dev")
}

func TestControllerGitCannotRunHelpers(t *testing.T) {
	d, _ := repo(t)
	run := func(args ...string) {
		t.Helper()
		if _, err := Git(d, args...); err != nil {
			t.Fatal(args[0], err)
		}
	}
	// Synthetic local attributes request a required external clean filter.
	// No new process outside system Git may execute on the controller.
	marker := filepath.Join(t.TempDir(), "marker")
	run("config", "filter.fixture.clean", "touch "+marker)
	run("config", "filter.fixture.required", "true")
	if err := os.WriteFile(filepath.Join(d, ".gitattributes"), []byte("*.txt filter=fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "input.txt"), []byte("value"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(d, "add", "input.txt"); err == nil {
		t.Fatal("external driver was allowed")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("repository started a controller command")
	}
	// The permanent restriction must die with the short-lived launch thread.
	if err := exec.CommandContext(t.Context(), "/usr/bin/true").Run(); err != nil {
		t.Fatal("Git restriction leaked into another operation")
	}
}

func TestCommitMessageBytes(t *testing.T) {
	for _, raw := range []string{
		"encoding UTF-16BE\n\nmessage",
		"tree object\n\nmsg\x00tail",
		"tree object\n\n\xff",
		"tree object\nmissing separator",
	} {
		if scanLines(strings.NewReader(raw), false) == nil {
			t.Fatal("ambiguous commit message was accepted")
		}
	}
	if err := scanLines(strings.NewReader("encoding UTF-8\n\nBoundary ≤ 100"), false); err != nil {
		t.Fatal(err)
	}
}

func TestHistorySeparatesMessagesAndPatches(t *testing.T) {
	for _, mode := range []string{"header", "colors", "reverted", "model", "output_encoding", "declared_encoding"} {
		t.Run(mode, func(t *testing.T) {
			dir, base := repo(t)
			git := func(args ...string) string {
				t.Helper()
				s, e := Git(dir, args...)
				if e != nil {
					t.Fatal(args[0], e)
				}
				return s
			}
			git("config", "color.ui", "always")
			git("config", "color.diff", "always")
			git("config", "log.showSignature", "true")
			message, data := "sample", "sample"
			bad, expected := "secret="+rand.Text(), "HYGIENE_PRIVATE"
			switch mode {
			case "header":
				message = "sample\n\ndiff --git a/example b/example\n" + bad
			case "colors", "reverted":
				data = bad
			case "model":
				message += "\n\ndiff --git a/sample b/sample\n" + strings.Join([]string{"claude", "sonnet", "unapproved"}, "-")
				expected = "HYGIENE_MODEL"
			case "output_encoding":
				git("config", "i18n.logOutputEncoding", "UTF-16BE")
				message = bad
			case "declared_encoding":
				git("config", "i18n.commitEncoding", "IBM037")
				git("config", "i18n.logOutputEncoding", "UTF-8")
				message = bad
			}
			name := filepath.Join(dir, "draft")
			if err := os.WriteFile(name, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			git("add", "draft")
			git("commit", "-m", message)
			if mode == "reverted" {
				git("rm", "draft")
				git("commit", "-m", "remove draft")
			}
			if err := Inspect(dir, base, git("rev-parse", "HEAD")); err == nil || !strings.HasPrefix(err.Error(), expected) || strings.Contains(err.Error(), bad) {
				t.Fatalf("missing safe %s diagnostic", expected)
			}
		})
	}
}
