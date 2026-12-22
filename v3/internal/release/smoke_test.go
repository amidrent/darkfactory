package release

import (
	"context"
	"df3/internal/book"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSmokeActionAndBoundedDeadline(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for project, action := range map[string]string{
		"darkfactory": "factory-live", "agent-catalog": "catalog-read", "bsu-cabinet-skill": "cabinet-read",
		"lh-interview-coach": "coach-read", "hilbert-agent": "hilbert-read", "music-restoration": "audio-read",
		"autoresearcher": "research-read", "armwrestling-world-model": "model-read",
	} {
		rule := publicationPolicy(project)
		p, spy := testPipeline(t, project, rule.branch, rule.visibility)
		plan, _ := spy.Plan(sha)
		a := Action{targetDigest, book.ReleaseSmoke, action, project, rule.branch, sha, plan.ManifestSHA256}
		if !plan.matches(p, sha) || !a.Valid(plan) {
			t.Fatal("missing fixed action", project)
		}
		for _, d := range []time.Duration{-time.Second, 0, time.Millisecond, time.Second, time.Second + 1, 300 * time.Second, 301 * time.Second} {
			plan.SmokeTimeout = d
			if plan.matches(p, sha) != (d == time.Second || d == 300*time.Second) {
				t.Fatalf("%s: accepted wrong timeout %v", project, d)
			}
		}
		plan.SmokeTimeout = time.Minute
		for _, bad := range []string{"", "echo", "smoke", "./probe", action + " ", action + ";exit", action + "\n", action + " --flag"} {
			other := a
			other.Name = bad
			malformed := plan
			malformed.SmokeAction = bad
			if other.Valid(plan) || other.Valid(malformed) || malformed.matches(p, sha) {
				t.Fatalf("unreviewed action %q", bad)
			}
		}
		for _, mutate := range []func(*Action){
			func(a *Action) { a.Stage = "rollback" }, func(a *Action) { a.Stage = "../smoke" },
			func(a *Action) { a.Name = "deploy" }, func(a *Action) { a.Branch = "refs/heads/" + a.Branch },
			func(a *Action) { a.Project += "-other" }, func(a *Action) { a.SHA = plan.Base },
			func(a *Action) { a.Key = "" }, func(a *Action) { a.ManifestSHA256 = strings.Repeat("1", 64) },
		} {
			bad := a
			mutate(&bad)
			if bad.Valid(plan) {
				t.Fatal("unbound action", bad)
			}
		}
	}
}

func TestInvocationIsOneShotAndCannotComeFromHookJSON(t *testing.T) {
	_, spy := testPipeline(t, publishingProject, "main", "public")
	op := pushOperation(spy, strings.Repeat("a", 40))
	op.intent.Stage = book.ReleaseCI
	op.intent.ID = op.intent.StageKey(op.intent.Stage)
	plan := op.target
	a := Action{op.intent.ID, book.ReleaseCI, book.ReleaseCI, plan.Project, plan.Branch, plan.SHA, plan.ManifestSHA256}
	inv := Invocation{a, op}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	b, err := json.Marshal(inv)
	var replay Invocation
	if err != nil || json.Unmarshal(b, &replay) != nil || replay.Action != a || replay.claim(ctx, plan) {
		t.Fatal("wire data conferred launch authority")
	}
	other := plan
	other.AskPass += "-other"
	if inv.claim(ctx, other) || inv.claim(context.Background(), plan) {
		t.Fatal("accepted changed pins or an unbounded call")
	}
	copy := inv
	if !inv.claim(ctx, plan) || copy.claim(ctx, plan) {
		t.Fatal("expected exactly one invocation")
	}
}

func TestInvocationExecutesFixedToolWithBoundedStreams(t *testing.T) {
	t.Setenv("PARENT_ONLY", "must-not-propagate")
	_, spy := testPipeline(t, publishingProject, "main", "public")
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, body string
		timeout    time.Duration
	}{
		{"request", `exec /usr/bin/tee`, time.Second},
		{"stdout", `exec /usr/bin/head -c 65537 /dev/zero`, time.Second},
		{"stderr", `exec /usr/bin/head -c 65537 /dev/zero >&2`, time.Second},
		{"nonzero", `printf 'partial'; exit 3`, time.Second},
		{"deadline", `exec /usr/bin/sleep 10`, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := pushOperation(spy, sha)
			op.intent.Stage = book.ReleaseSmoke
			op.intent.ID = op.intent.StageKey(op.intent.Stage)
			target := op.target
			a := Action{op.intent.ID, book.ReleaseSmoke, target.SmokeAction, target.Project, target.Branch, sha, target.ManifestSHA256}
			inv := Invocation{a, op}
			// A fixed fixture executable checks argv and environment, then
			// returns stdin unmodified or simulates one bounded failure.
			body := "#!/bin/sh\n[ $# = 2 ] && [ \"$1\" = catalog-read ] && [ \"$2\" = " + sha + " ] && [ -z \"$PARENT_ONLY\" ] || exit 5\n" + tc.body + "\n"
			if err := os.WriteFile(filepath.Join(filepath.Dir(target.AskPass), a.Stage), []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			out, err := inv.Execute(ctx, target)
			if tc.name == "request" {
				want, _ := json.Marshal(a)
				if err != nil || string(out) != string(want) {
					t.Fatal("changed command, environment or request", err)
				}
			} else if err == nil || len(out) != 0 || tc.name == "deadline" && ctx.Err() == nil {
				t.Fatal("accepted unbounded, failed or late output", err)
			}
		})
	}
}

func TestStageReceiptIsNotAnEcho(t *testing.T) {
	for _, stage := range []string{book.ReleaseCI, book.ReleaseDeploy, book.ReleaseSmoke} {
		a := Action{digest([]byte(stage)), stage, stage, publishingProject, "main", strings.Repeat("a", 40), targetDigest}
		if stage == book.ReleaseSmoke {
			a.Name = "catalog-read"
		}
		for _, passed := range []bool{false, true} {
			got, log, err := checkReceipt(receipt(a, passed), a)
			if err != nil || passed != got || !passed != validDigest(log) {
				t.Fatalf("%s: lost definite result %t: %v", stage, passed, err)
			}
		}
		good := string(receipt(a, true))
		bad := []string{
			"", a.SHA, "200", `{"healthy":true}`, good + good, good + strings.Repeat(" ", 65537),
			strings.Replace(good, a.SHA, strings.Repeat("c", 40), 1),
			strings.Replace(good, a.Key, digest([]byte("other")), 1),
			strings.Replace(good, a.ManifestSHA256, digest([]byte("different")), 1),
			strings.Replace(good, `"project"`, `"PROJECT"`, 1),
			strings.Replace(good, `"main"`, `"master"`, 1),
			strings.Replace(good, `:true`, `:false`, 1),
			strings.Replace(good, `:true`, `:null`, 1),
			`{"SHA":"` + a.SHA + `",` + good[1:], `{"extra":true,` + good[1:],
			`{"log_sha256":"` + targetDigest + `",` + good[1:],
		}
		for _, raw := range bad {
			if ok, _, err := checkReceipt([]byte(raw), a); ok || err == nil {
				t.Errorf("%s: ambiguous or unbound evidence accepted (%d bytes)", stage, len(raw))
			}
		}
	}
}

func TestParseTarget(t *testing.T) {
	const revision, primary = "/installed/revision", "/installed/entry"
	base, sha := strings.Repeat("b", 40), strings.Repeat("a", 40)
	baseline := map[string]string{revision: digest([]byte(base + "\n")), primary: digest([]byte("entry"))}
	target := maps.Clone(baseline)
	target[revision] = digest([]byte(sha + "\n"))
	pin := digest([]byte("adapter"))
	site := map[string]any{
		"binding_sha256": targetDigest, "task": "T01", "attempt": "A1", "candidate": sha,
		"l1_sha256": digest([]byte("passed")), "artifacts": target, "revision": revision, "primary": primary,
		"tools": map[string]string{"observe": pin, "checks": pin, "catalog-read": pin},
		"probe": map[string]string{}, "activation_key": digest([]byte("public key")),
	}
	encode := func(m map[string]any) []byte {
		t.Helper()
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	raw := encode(site)
	rejectFor := func(project, name string, data []byte) {
		t.Helper()
		if got, err := ParseTarget(project, data, sha, targetDigest, baseline); !errors.Is(err, book.ErrDenied) || got != nil {
			t.Errorf("%s/%s: expected target denial, got %v, %v", project, name, got, err)
		}
	}
	reject := func(name string, data []byte) {
		t.Helper()
		rejectFor(publishingProject, name, data)
	}
	rejectFor("unlisted", "unknown project", raw)
	reject("legacy target", encode(map[string]any{"sha": sha, "binding_sha256": targetDigest, "artifacts": target}))
	reject("extra field", []byte(`{"extra":true,`+string(raw[1:])))
	reject("case alias", []byte(strings.Replace(string(raw), `"task"`, `"Task"`, 1)))
	reject("duplicate field", []byte(`{"task":"T01",`+string(raw[1:])))
	reject("duplicate tool", []byte(strings.Replace(string(raw), `"tools":{`, `"tools":{"checks":null,`, 1)))
	reject("trailing object", append(raw, '{', '}'))
	for key := range site {
		m := maps.Clone(site)
		delete(m, key)
		reject("missing "+key, encode(m))
		m[key] = nil
		reject("null "+key, encode(m))
	}
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"wrong candidate", "candidate", base},
		{"wrong binding", "binding_sha256", digest(nil)},
		{"bad L1", "l1_sha256", strings.Repeat("0", 64)},
		{"empty task", "task", ""},
		{"empty attempt", "attempt", ""},
		{"short key", "activation_key", sha},
		{"non-hex key", "activation_key", strings.Repeat("g", 64)},
		{"zero key", "activation_key", strings.Repeat("0", 64)},
		{"same revision and primary", "revision", primary},
		{"unknown revision", "revision", revision + ".old"},
		{"unknown primary", "primary", primary + ".old"},
		{"unchanged", "artifacts", baseline},
		{"stale revision with changed primary", "artifacts", map[string]string{revision: baseline[revision], primary: pin}},
		{"revision without LF with changed primary", "artifacts", map[string]string{revision: digest([]byte(sha)), primary: pin}},
		{"partial", "artifacts", map[string]string{revision: target[revision]}},
		{"substituted", "artifacts", map[string]string{revision: target[revision], primary + ".old": pin}},
		{"bad artifact", "artifacts", map[string]string{revision: target[revision], primary: strings.Repeat("0", 64)}},
		{"missing action", "tools", map[string]string{"observe": pin, "checks": pin}},
		{"missing observe", "tools", map[string]string{"other": pin, "checks": pin, "catalog-read": pin}},
		{"missing checks", "tools", map[string]string{"observe": pin, "other": pin, "catalog-read": pin}},
		{"extra tool", "tools", map[string]string{"observe": pin, "checks": pin, "catalog-read": pin, "extra": pin}},
		{"bad action", "tools", map[string]string{"observe": pin, "checks": pin, "../probe": pin}},
		{"another project's action", "tools", map[string]string{"observe": pin, "checks": pin, "audio-read": pin}},
		{"bad tool pin", "tools", map[string]string{"observe": pin, "checks": pin, "catalog-read": "bad"}},
		{"not a probe map", "probe", []string{pin}},
	} {
		m := maps.Clone(site)
		m[tc.field] = tc.value
		reject(tc.name, encode(m))
	}
	for _, tc := range []struct {
		project, action string
		probe           map[string]string
	}{
		{"darkfactory", "factory-live", map[string]string{}},
		{"agent-catalog", "catalog-read", map[string]string{}},
		{"bsu-cabinet-skill", "cabinet-read", map[string]string{}},
		{"lh-interview-coach", "coach-read", map[string]string{"listener": pin}},
		{"hilbert-agent", "hilbert-read", map[string]string{}},
		{"music-restoration", "audio-read", map[string]string{"reference": pin, "baseline": pin, "candidate": pin}},
		{"autoresearcher", "research-read", map[string]string{"baseline": pin, "candidate": pin}},
		{"armwrestling-world-model", "model-read", map[string]string{}},
	} {
		m := maps.Clone(site)
		m["tools"] = map[string]string{"observe": pin, "checks": pin, tc.action: pin}
		m["probe"] = tc.probe
		if got, err := ParseTarget(tc.project, encode(m), sha, targetDigest, baseline); err != nil || !maps.Equal(got, target) {
			t.Fatalf("%s: target not pinned: %v, %v", tc.project, got, err)
		}
		extra := maps.Clone(tc.probe)
		extra["extra"] = pin
		m["probe"] = extra
		rejectFor(tc.project, "extra probe key", encode(m))
		for key := range tc.probe {
			bad := maps.Clone(tc.probe)
			m["probe"] = bad
			bad[key] = strings.Repeat("0", 64)
			rejectFor(tc.project, "invalid probe pin "+key, encode(m))
			delete(bad, key)
			rejectFor(tc.project, "missing probe key "+key, encode(m))
			bad["other"] = pin
			rejectFor(tc.project, "substituted probe key "+key, encode(m))
		}
	}
}

func TestObserveInstallationRequiresEveryApprovedDigest(t *testing.T) {
	dir := t.TempDir()
	one, two := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	plan := Target{Base: strings.Repeat("b", 40), SHA: strings.Repeat("a", 40)}
	baseline := map[string]string{one: digest([]byte("old")), two: digest([]byte("second"))}
	target := map[string]string{one: digest([]byte("new")), two: digest([]byte("changed"))}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		got, err := ObserveInstallation(t.Context(), plan, baseline, target)
		if got != want || (err == nil) != (want != "") {
			t.Fatalf("observed %q, %v; want %q", got, err, want)
		}
	}
	write(one, "old")
	check("")
	write(two, "second")
	check(plan.Base)
	write(one, "new")
	check("")
	write(two, "changed")
	check(plan.SHA)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ObserveInstallation(ctx, plan, baseline, target); err == nil {
		t.Fatal("cancelled observation succeeded")
	}
	write(two, "foreign")
	check("")
	write(two, "changed")
	if err := os.Rename(two, two+".other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(two+".other", two); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestNoHTTPOrTransportFallback(t *testing.T) {
	p, spy := testPipeline(t, publishingProject, "main", "public")
	sha := strings.Repeat("a", 40)
	for _, stage := range []string{"push", "ci", "deploy", "smoke", "rollback"} {
		if got, err := p.Step(t.Context(), stage, sha); got != "" || err == nil {
			t.Fatal("direct action without a committed intent", stage)
		}
	}
	p.Runner, p.Fallback = nil, spy
	for _, stage := range []string{"push", "ci", "deploy", "smoke", "rollback"} {
		if _, err := p.Step(t.Context(), stage, spy.plan.Base); err == nil {
			t.Fatal("untyped fallback", stage)
		}
	}
	// Use the in-memory transport; never dial the listener.
	srv := httptest.NewUnstartedServer(nil)
	defer srv.Close()
	p.HealthURL = "http://" + srv.Listener.Addr().String() + "/health"
	if !p.Valid() {
		t.Fatal("diagnostic probe fixture")
	}
	if _, err := p.probe(t.Context(), sha, probeResponse{t, p.HealthURL, http.StatusOK, ""}); err == nil {
		t.Fatal("bare HTTP success")
	}
	p.Runner = spy
	if _, err := p.Step(t.Context(), book.ReleaseSmoke, spy.plan.Base); err == nil {
		t.Fatal("HTTP diagnostic selected as a release action")
	}
	if len(spy.lookups)+len(spy.stages)+len(spy.actions) != 0 {
		t.Fatal("unauthorized request reached a runner")
	}
}

func TestSmokeRequiresIndependentActivationHealthAndRemote(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []string{"old activation", "stale install", "wrong key", "wrong branch", "wrong action", "echo", "oversize", "nonzero", "remote drift", "unhealthy", "timeout", "valid"} {
		t.Run(tc, func(t *testing.T) {
			p, spy := testPipeline(t, publishingProject, "main", "public")
			spy.plan.SmokeTimeout = time.Second
			op := pushOperation(spy, sha)
			v := op.intent
			v.ID, v.Stage = v.StageKey(book.ReleaseSmoke), book.ReleaseSmoke
			v.Expected.Remote, v.Expected.Deployed = sha, sha
			op.intent = v
			p.effect = op
			spy.remote, spy.installed = sha, sha
			spy.activation, _ = json.Marshal(map[string]string{"deployment_key": v.StageKey(book.ReleaseDeploy), "manifest_sha256": v.TargetManifestSHA256, "active_sha": sha})
			if tc == "old activation" {
				spy.activation = []byte(strings.Replace(string(spy.activation), v.StageKey(book.ReleaseDeploy), digest(nil), 1))
			} else if tc == "stale install" {
				spy.installed = spy.plan.Base
			}
			spy.run = func(ctx context.Context, a Action) ([]byte, error) {
				if a.Name != "catalog-read" || a.Key != v.ID || a.SHA != sha {
					t.Fatal("wrong smoke binding")
				}
				switch tc {
				case "wrong key":
					a.Key = digest(nil)
				case "wrong branch":
					a.Branch = "master"
				case "wrong action":
					a.Name = "audio-read"
				case "echo":
					return []byte(sha), nil
				case "oversize":
					return append(receipt(a, true), make([]byte, 64<<10)...), nil
				case "nonzero":
					return receipt(a, true), book.ErrDenied
				case "remote drift":
					spy.remote = spy.plan.Base
				case "timeout":
					<-ctx.Done()
				}
				return receipt(a, tc != "unhealthy"), nil
			}
			got, err := p.Step(t.Context(), v.Stage, sha)
			switch tc {
			case "valid":
				if err != nil || got != sha || op.result.Outcome != book.ReleaseOK || op.result.Observed != v.Expected {
					t.Fatal("healthy installation rejected", err)
				}
			case "unhealthy":
				if err == nil || got != "" || op.result.Outcome != book.ReleaseFailed || !validDigest(op.result.FailureDigest) || !validDigest(op.result.LogSHA256) {
					t.Fatal("lost definite failure", err)
				}
			default:
				if !errors.Is(err, ErrUncertain) || got != "" || op.result.Outcome != book.ReleaseUncertain {
					t.Fatalf("incomplete smoke accepted: %q, %v", got, err)
				}
			}
			if !validDigest(op.result.EvidenceSHA256) || (tc == "old activation" || tc == "stale install") && len(spy.actions) != 0 {
				t.Fatal("missing evidence or ran on unverified activation")
			}
		})
	}
}
