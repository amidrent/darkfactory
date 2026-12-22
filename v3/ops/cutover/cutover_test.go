package cutover

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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

func TestGenerateFleetBillingModes(t *testing.T) {
	home := t.TempDir()
	outPath := filepath.Join(home, "fleet.yaml")
	cmd := exec.CommandContext(t.Context(), "bash", "generate-fleet.sh", "--home", home, "--input", "fleet-prod.json", "--output", outPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate-fleet.sh on fleet-prod.json failed: %v\n%s", err, out)
	}
	yamlBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Projects []struct {
			Project      string            `yaml:"project"`
			BillingModes map[string]string `yaml:"billing_modes"`
		} `yaml:"projects"`
	}
	if err := yaml.Unmarshal(yamlBytes, &parsed); err != nil {
		t.Fatalf("failed to parse generated fleet.yaml: %v", err)
	}
	if len(parsed.Projects) == 0 {
		t.Fatal("generated fleet.yaml has no projects")
	}
	wantActive := []string{
		"agy/claude-opus-5.5",
		"codex/gpt-6.3-astra",
		"agy/gemini-4-neon",
		"pi/deepseek-v4.1-flash",
		"agy/gemini-helium",
	}
	wantAbsent := []string{"pi/deepseek-v4-pro", "devin/swe-2.1"}
	for _, proj := range parsed.Projects {
		if len(proj.BillingModes) != len(wantActive) {
			t.Fatalf("project %s: got %d billing_modes (%v), want %d", proj.Project, len(proj.BillingModes), proj.BillingModes, len(wantActive))
		}
		for _, sid := range wantActive {
			if got := proj.BillingModes[sid]; got != "subscription" {
				t.Fatalf("project %s: billing_modes[%q] = %q, want subscription", proj.Project, sid, got)
			}
		}
		for _, sid := range wantAbsent {
			if _, ok := proj.BillingModes[sid]; ok {
				t.Fatalf("project %s: disabled seat %q must not appear in billing_modes", proj.Project, sid)
			}
		}
	}

	raw, err := os.ReadFile("fleet-prod.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(seats []any)
	}{
		{"invalid_string", func(seats []any) { seats[1].(map[string]any)["billing_mode"] = "unverified" }},
		{"non_string", func(seats []any) { seats[1].(map[string]any)["billing_mode"] = 123 }},
		{"metered_unsupported", func(seats []any) { seats[1].(map[string]any)["billing_mode"] = "metered" }},
		{"unauthorized_free", func(seats []any) { seats[1].(map[string]any)["billing_mode"] = "free" }},
		{"missing_active_billing_mode", func(seats []any) { delete(seats[1].(map[string]any), "billing_mode") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			tc.mutate(doc["seats"].([]any))
			badPath := filepath.Join(t.TempDir(), "bad-fleet.json")
			b, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(badPath, b, 0600); err != nil {
				t.Fatal(err)
			}
			badCmd := exec.CommandContext(t.Context(), "bash", "generate-fleet.sh", "--validate-only", "--input", badPath)
			out, err := badCmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected failure for %s, got success:\n%s", tc.name, out)
			}
			if !strings.Contains(string(out), "billing_mode") {
				t.Fatalf("expected failure output for %s to mention billing_mode, got:\n%s", tc.name, out)
			}
		})
	}

	t.Run("allowed_free_seat", func(t *testing.T) {
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		seats := doc["seats"].([]any)
		seats = append(seats, map[string]any{
			"provider":     "pi",
			"family":       "deepseek",
			"model":        "deepseek-v4.1-flash-free",
			"billing_mode": "free",
			"enabled":      true,
		})
		doc["seats"] = seats
		inPath := filepath.Join(t.TempDir(), "free-fleet.json")
		freeOut := filepath.Join(t.TempDir(), "free-fleet.yaml")
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inPath, b, 0600); err != nil {
			t.Fatal(err)
		}
		okCmd := exec.CommandContext(t.Context(), "bash", "generate-fleet.sh", "--home", t.TempDir(), "--input", inPath, "--output", freeOut)
		if out, err := okCmd.CombinedOutput(); err != nil {
			t.Fatalf("expected allowlisted free seat to succeed, got %v:\n%s", err, out)
		}
		freeBytes, err := os.ReadFile(freeOut)
		if err != nil {
			t.Fatal(err)
		}
		var freeParsed struct {
			Projects []struct {
				BillingModes map[string]string `yaml:"billing_modes"`
			} `yaml:"projects"`
		}
		if err := yaml.Unmarshal(freeBytes, &freeParsed); err != nil {
			t.Fatal(err)
		}
		if got := freeParsed.Projects[0].BillingModes["pi/deepseek-v4.1-flash-free"]; got != "free" {
			t.Fatalf("expected pi/deepseek-v4.1-flash-free billing_mode=free, got %q", got)
		}
	})
}
