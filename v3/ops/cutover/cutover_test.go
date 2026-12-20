package cutover

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestProvisionCLIHomesGitIdentity(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "cli")
	fleet := filepath.Join(home, "fleet.json")
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(bin string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", bin, err, out)
		}
		return string(out)
	}
	check := func(project, name, email string) {
		t.Helper()
		path := filepath.Join(root, project, ".gitconfig")
		if st, err := os.Lstat(path); err != nil || st.Mode() != 0600 {
			t.Fatalf("%s: expected regular 0600 file, got %v, %v", project, st, err)
		}
		for key, want := range map[string]string{"user.name": name, "user.email": email} {
			if got := run("git", "config", "--file", path, "--get", key); got != want+"\n" {
				t.Errorf("%s %s: got %q, want %q", project, key, got, want)
			}
		}
	}
	write(fleet, `{"projects":[{"project":"legacy"},{"project":"custom"},{"project":"custom_placeholder_email"}]}`)
	run("bash", "provision-cli-homes.sh", fleet, root)
	check("legacy", "Factory", "factory@localhost")
	// Match the unquoted file produced by older releases.
	write(filepath.Join(root, "legacy", ".gitconfig"), "[user]\n\tname = Factory\n\temail = factory@localhost\n")
	custom := "# previously factory@localhost\n[user]\nname = Custom Dev\nemail = custom@localhost\n[core]\neditor = true\n"
	customPath := filepath.Join(root, "custom", ".gitconfig")
	write(customPath, custom)
	customPlaceholderEmail := "[user]\n\tname = Custom Project Bot\n\temail = factory@localhost\n[core]\n\teditor = true\n[include]\n\tpath = /tmp/custom.inc\n"
	customPlaceholderPath := filepath.Join(root, "custom_placeholder_email", ".gitconfig")
	write(customPlaceholderPath, customPlaceholderEmail)
	const hostName = `Test "Dev" \ #1; Test`
	run("git", "config", "--global", "user.name", hostName)
	run("git", "config", "--global", "user.email", "test-dev@localhost")
	write(fleet, `{"projects":[{"project":"legacy"},{"project":"custom"},{"project":"custom_placeholder_email"},{"project":"fresh"}]}`)
	run("bash", "provision-cli-homes.sh", fleet, root)
	check("fresh", hostName, "test-dev@localhost")
	check("legacy", hostName, "test-dev@localhost")
	if got, err := os.ReadFile(customPath); err != nil || string(got) != custom {
		t.Fatalf("custom config changed: %q, err=%v", got, err)
	}
	if got, err := os.ReadFile(customPlaceholderPath); err != nil || string(got) != customPlaceholderEmail {
		t.Fatalf("custom config with factory@localhost email was overwritten: %q, err=%v", got, err)
	}
	run("git", "config", "--global", "user.name", "Invalid\n")
	write(fleet, `{"projects":[{"project":"controls"}]}`)
	run("bash", "provision-cli-homes.sh", fleet, root)
	check("controls", "Factory", "test-dev@localhost")
}
