package cutover

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Independent, synthetic observations. No real interface, listener, systemd
// manager, SSH target, signing material or Android device is needed at L1.
type cpObject map[string]any

type planeCase struct {
	doc, plan, worker, hub, phone, outside cpObject
	stages, http                           map[string]cpObject
	cert, apk                              string
}

func cpDigest(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

func cpRead(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func cpColon(hex string) string {
	var pairs []string
	for i := 0; i < len(hex); i += 2 {
		pairs = append(pairs, hex[i:i+2])
	}
	return strings.Join(pairs, ":")
}

func cpFixture(t *testing.T, rollback bool) *planeCase {
	t.Helper()
	const (
		app      = "org.example.owner"
		host     = "hub.example.test"
		origin   = "https://" + host
		local    = "127.0.0.1:7313"
		relay    = "127.0.0.1:17314"
		dal      = "/.well-known/assetlinks.json"
		manifest = `{"display":"standalone"}`
	)
	hubIP := netip.AddrFrom4([4]byte{100, 64, 0, 1})
	workerIP := hubIP.Next()
	addr := netip.AddrPortFrom(workerIP, 7313).String()
	f := &planeCase{stages: map[string]cpObject{}, http: map[string]cpObject{},
		cert: cpColon(strings.ToUpper(cpDigest("synthetic DER"))), apk: strings.ToUpper(cpDigest("synthetic APK"))}
	statement := fmt.Sprintf(`[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":%q,"sha256_cert_fingerprints":[%q]}}]`, app, f.cert)
	receipt := fmt.Sprintf("VERIFIED versionName=0.3.5 versionCode=3005 bytes=123 apk_sha256=%s cert_der_sha256=%s schemes=v2+v3\n", f.apk, f.cert)
	unit := cpDigest(cpRead(t, "systemd/df3-live-serve.service"))
	relayUnit := cpDigest(cpRead(t, "systemd/df-tailnet-relay.service"))
	f.worker = cpObject{"config": cpDigest("worker"), "id": "worker", "host": "worker.example.test", "ip": workerIP.String(),
		"origin": origin, "owner": cpDigest("owner"), "hub_ip": hubIP.String(), "worker_addr": addr,
		"peer": cpDigest("client"), "leaf": cpDigest("server"), "dal": cpDigest(statement)}
	f.hub = cpObject{"config": cpDigest("hub"), "id": "hub", "host": host, "ip": hubIP.String(), "origin": origin,
		"owner": cpDigest("owner"), "hub_ip": hubIP.String(), "worker_addr": addr, "serve_uid": 0,
		"peer": cpDigest("server"), "leaf": cpDigest("client")}
	w := cpObject{"pins": f.worker, "unit": cpDigest("loopback"), "binary": cpDigest("old"), "ports": []string{local},
		"manifest": cpDigest("old-manifest"), "https": []string{"coach:443"}, "coach": cpDigest("coach"), "serve": cpObject{}}
	h := cpObject{"pins": f.hub, "unit": relayUnit, "binary": "", "ports": []string{}, "https": []string{}, "serve": cpObject{}}
	f.plan = cpObject{"revision": strings.Repeat("a", 40), "before": cpObject{"worker": w, "hub": h}, "policy": cpDigest("approval"),
		"binary": cpDigest("candidate"), "manifest": cpDigest(manifest), "release": cpDigest(receipt), "app_id": app,
		"control": "control.example.test", "request": cpObject{"Project": "lab", "Text": "approved check", "Outcome": "observed"}}
	var stages []cpObject
	stage := func(name string, listener, running, mapped bool) {
		worker, hub := maps.Clone(w), maps.Clone(h)
		if listener {
			worker["unit"], worker["binary"], worker["manifest"] = unit, f.plan["binary"], f.plan["manifest"]
			worker["ports"] = []string{local, addr}
			worker["owner_tcp"] = "denied"
			hub["direct_worker"] = "certificate-required"
		}
		if running {
			hub["binary"], hub["ports"], hub["direct_relay"] = f.plan["binary"], []string{relay}, "closed"
		}
		if mapped {
			hub["serve"] = cpObject{"TCP": cpObject{"443": cpObject{"HTTPS": true}}, "Web": cpObject{host + ":443": cpObject{
				"Handlers": cpObject{"/": cpObject{"Proxy": "http://" + relay}}}}}
		}
		item := cpObject{"name": name, "worker": worker, "hub": hub}
		stages = append(stages, item)
		f.stages[name] = item
	}
	if rollback {
		stage("rollback-start", true, true, true)
		stage("close-relay", true, false, true)
		stage("unmap", true, false, false)
		stage("restore", false, false, false)
		f.doc = cpObject{"mode": "rollback", "plan": f.plan, "stages": stages}
		return f
	}
	stage("preflight", false, false, false)
	stage("worker", true, false, false)
	stage("relay", true, true, false)
	for _, name := range []string{"mapping", "probe", "phone"} {
		stage(name, true, true, true)
	}
	f.outside = cpObject{"host": host, "ip": hubIP.String(), "control": f.plan["control"], "nonce": "fixture", "dns": "nxdomain", "tcp": "denied"}
	f.phone = cpObject{"usb": "device", "qemu": "0", "boot_qemu": "", "apk": f.apk, "links": fmt.Sprintf(
		"%s:\n  Signatures: [%s]\n  Domain verification state:\n    %s: verified\n", app, f.cert, host),
		"checks": []string{"physical-owner-usb", "toolbar-free-cold", "toolbar-free-warm", "deep-link-back", "theme-talkback-keyboard",
			"protected-read-action", "loss-no-cached-data", "rejoin", "custom-tab-fallback"}}
	var wire []cpObject
	reply := func(label, method, path string, status int, text string, headers cpObject) {
		row := cpObject{"method": method, "path": path, "status": status, "response": text}
		if headers != nil {
			row["response_headers"] = headers
		}
		wire = append(wire, row)
		f.http[label] = row
	}
	dalHeaders := cpObject{"content-length": fmt.Sprint(len(statement)), "content-type": "application/json", "x-content-type-options": "nosniff"}
	reply("dal", "GET", dal, 200, statement, dalHeaders)
	reply("head", "HEAD", dal, 200, "", maps.Clone(dalHeaders))
	for _, suffix := range []string{"/", "?", "?v=1", ".bak"} {
		reply(suffix, "GET", dal+suffix, 403, "", nil)
	}
	reply("encoded", "GET", "/.well-known/%61ssetlinks.json", 403, "", nil)
	reply("method", "POST", dal, 403, "", nil)
	reply("health", "GET", "/healthz", 403, "", nil)
	reply("mini", "GET", "/miniapp/", 403, "", nil)
	secure := cpObject{"cache-control": "no-store", "x-frame-options": "DENY"}
	reply("shell", "GET", "/", 200, "<html></html>", secure)
	reply("manifest", "GET", "/manifest.webmanifest", 200, manifest, nil)
	read := func(label, requests string) {
		headers := maps.Clone(secure)
		headers["content-type"] = "application/json"
		reply(label, "GET", "/api/state?mode=live", 200, `{"Writable":true,"Demo":false,"Projects":{"lab":{}},"Requests":`+requests+`}`, headers)
	}
	post := func(label, from, site, content string, status int) {
		reply(label, "POST", "/api/request?mode=live", status, "", nil)
		headers := cpObject{"Content-Type": content}
		if from != "" {
			headers["Origin"] = from
		}
		if site != "" {
			headers["Sec-Fetch-Site"] = site
		}
		f.http[label]["body"], f.http[label]["headers"] = f.plan["request"], headers
	}
	read("read", `{}`)
	post("missing-origin", "", "same-origin", "application/json", 403)
	post("wrong-origin", "https://worker.example.test", "same-origin", "application/json", 403)
	post("null", "null", "same-origin", "application/json", 403)
	post("csrf", origin, "cross-site", "application/json", 403)
	post("missing-site", origin, "", "application/json", 403)
	post("content", origin, "same-origin", "text/plain", 403)
	read("after-denials", `{}`)
	post("write", origin, "same-origin", "application/json", 204)
	read("after", `{"R1":{"Project":"lab","Title":"approved check","Outcome":"observed"}}`)
	f.doc = cpObject{"mode": "forward", "plan": f.plan, "stages": stages, "receipt": receipt, "approved_dal": statement,
		"device": f.phone, "outside": f.outside, "http": wire}
	return f
}

func (f *planeCase) node(stage, role string) cpObject { return f.stages[stage][role].(cpObject) }

func (f *planeCase) changeDAL(from, to string) {
	raw := strings.ReplaceAll(f.http["dal"]["response"].(string), from, to)
	f.http["dal"]["response"] = raw
	f.doc["approved_dal"] = raw
	f.worker["dal"] = cpDigest(raw)
	for _, key := range []string{"dal", "head"} {
		f.http[key]["response_headers"].(cpObject)["content-length"] = fmt.Sprint(len(raw))
	}
}

func cpRun(t *testing.T, script, want string, args ...string) {
	t.Helper()
	home := t.TempDir()
	cmd := exec.CommandContext(t.Context(), script, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "LC_ALL=C"}
	out, err := cmd.CombinedOutput()
	if want == "" {
		if err != nil || !strings.Contains(string(out), "NOT LIVE") {
			t.Fatalf("offline gate: %v\n%s", err, out)
		}
	} else if err == nil || !strings.Contains(string(out), "CONTROL_PLANE: "+want) {
		t.Fatalf("expected rejection %s, got %v\n%s", want, err, out)
	}
	if strings.Contains(string(out), "example.test") || strings.Contains(string(out), "approved check") {
		t.Fatal("gate echoed private data")
	}
}

func (f *planeCase) run(t *testing.T, want string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "observations.json")
	data, err := json.Marshal(f.doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cpRun(t, "./control-plane.sh", want, "--offline", path)
}

func TestControlPlaneUnits(t *testing.T) {
	cpRun(t, "./control-plane.sh", "", "--self-test")
	for _, directive := range []string{"ProtectHome=yes", "PrivateDevices=true", "CapabilityBoundingSet=", "ProtectKernelTunables=yes", "ExecStartPre=/bin/true"} {
		t.Run(directive, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "systemd"), 0700); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"control-plane.sh", "systemd/df3-live-serve.service", "systemd/df-tailnet-relay.service"} {
				data := cpRead(t, path)
				if strings.Contains(path, "live-serve") {
					data = strings.Replace(data, "[Service]", "[Service]\n"+directive, 1)
				}
				if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cpRun(t, filepath.Join(dir, "control-plane.sh"), "UNIT", "--self-test")
		})
	}
}

func TestControlPlaneForward(t *testing.T) {
	cpFixture(t, false).run(t, "")
	lower := cpFixture(t, false)
	lower.changeDAL(lower.cert, strings.ToLower(lower.cert))
	lower.run(t, "")
	for _, tc := range []struct {
		name, code string
		change     func(*planeCase)
	}{
		{"collision", "PORT_COLLISION", func(f *planeCase) { f.plan["before"].(cpObject)["hub"].(cpObject)["ports"] = []string{"other"} }},
		{"old-serve-listener", "OLD_ROUTE", func(f *planeCase) {
			f.plan["before"].(cpObject)["worker"].(cpObject)["serve"] = cpObject{"TCP": cpObject{"7313": cpObject{"HTTPS": true}}}
		}},
		{"early-relay", "BIND_OR_ORDER", func(f *planeCase) { f.stages["worker"]["hub"] = f.stages["relay"]["hub"] }},
		{"early-worker", "STAGE_ORDER", func(f *planeCase) { f.stages["preflight"]["name"] = "worker" }},
		{"old-hub-443", "HUB_COLLISION", func(f *planeCase) { f.node("preflight", "hub")["https"] = []string{"busy"} }},
		{"worker-443", "WORKER_443", func(f *planeCase) { f.node("phone", "worker")["https"] = []string{"replacement"} }},
		{"coach-content", "WORKER_443", func(f *planeCase) { f.node("worker", "worker")["coach"] = cpDigest("changed") }},
		{"wildcard", "BIND_OR_ORDER", func(f *planeCase) {
			f.node("worker", "worker")["ports"] = []string{"127.0.0.1:7313", netip.IPv4Unspecified().String() + ":7313"}
		}},
		{"wildcard-v6", "BIND_OR_ORDER", func(f *planeCase) { f.node("relay", "hub")["ports"] = []string{"[::]:17314"} }},
		{"no-loopback", "BIND_OR_ORDER", func(f *planeCase) { f.node("probe", "worker")["ports"] = []any{f.worker["worker_addr"]} }},
		{"non-tailnet", "NODE_PIN", func(f *planeCase) { f.worker["ip"] = netip.IPv6Loopback().String() }},
		{"wrong-worker", "ROUTE_PIN", func(f *planeCase) { f.hub["worker_addr"] = "localhost:7313" }},
		{"owner-mismatch", "ROUTE_PIN", func(f *planeCase) { f.hub["owner"] = cpDigest("other") }},
		{"mtls-peer", "PEER_PIN", func(f *planeCase) { f.hub["peer"] = f.hub["leaf"] }},
		{"pin-drift", "PIN_DRIFT", func(f *planeCase) { f.node("probe", "worker")["pins"] = cpObject{} }},
		{"unit-drift", "SERVICE_DRIFT", func(f *planeCase) { f.node("worker", "worker")["unit"] = cpDigest("other") }},
		{"old-route", "OLD_ROUTE", func(f *planeCase) { f.node("phone", "hub")["serve"].(cpObject)["TCP"].(cpObject)["8443"] = cpObject{} }},
		{"missing-mapping", "HUB_MAPPING", func(f *planeCase) { f.node("mapping", "hub")["serve"] = cpObject{} }},
		{"remote-backend", "HUB_MAPPING", func(f *planeCase) {
			f.node("mapping", "hub")["serve"].(cpObject)["Web"].(cpObject)["hub.example.test:443"] = cpObject{"Handlers": cpObject{"/": cpObject{"Proxy": f.hub["worker_addr"]}}}
		}},
		{"early-mapping", "HUB_COLLISION", func(f *planeCase) { f.node("relay", "hub")["serve"] = f.node("mapping", "hub")["serve"] }},
		{"funnel", "FUNNEL", func(f *planeCase) {
			f.node("probe", "hub")["serve"].(cpObject)["AllowFunnel"] = cpObject{"hub.example.test:443": true}
		}},
		{"direct-relay", "DIRECT_RELAY", func(f *planeCase) { f.node("relay", "hub")["direct_relay"] = "accepted" }},
		{"direct-worker", "DIRECT_WORKER", func(f *planeCase) { f.node("worker", "hub")["direct_worker"] = "timeout" }},
		{"owner-bypassed-hub", "WORKER_ACL", func(f *planeCase) { f.node("probe", "worker")["owner_tcp"] = "connected" }},
		{"off-tailnet", "OFF_TAILNET", func(f *planeCase) { f.outside["tcp"] = "connected" }},
		{"public-dns", "OFF_TAILNET", func(f *planeCase) { f.outside["dns"] = "resolved" }},
		{"stale-external", "OFF_TAILNET", func(f *planeCase) { f.outside["nonce"] = "stale" }},
		{"unsigned", "RELEASE_PIN", func(f *planeCase) { delete(f.doc, "receipt") }},
		{"bad-signing-receipt", "RELEASE_CERT", func(f *planeCase) {
			raw := strings.ReplaceAll(f.doc["receipt"].(string), f.cert, cpColon(f.apk))
			f.doc["receipt"], f.plan["release"] = raw, cpDigest(raw)
		}},
		{"staged-dal", "DAL_PIN", func(f *planeCase) { f.worker["dal"] = cpDigest("different bytes") }},
		{"apk-as-cert", "DAL_CERT", func(f *planeCase) { f.changeDAL(f.cert, cpColon(f.apk)) }},
		{"missing-cert", "DAL_CERT", func(f *planeCase) { f.changeDAL(`"sha256_cert_fingerprints"`, `"wrong"`) }},
		{"wrong-app", "DAL_CERT", func(f *planeCase) { f.changeDAL("org.example.owner", "org.example.other") }},
		{"duplicate-key", "DUPLICATE_KEY", func(f *planeCase) { f.changeDAL(`"target":`, `"target":{},"target":`) }},
		{"head-body", "DAL_HTTP", func(f *planeCase) { f.http["head"]["response"] = "x" }},
		{"nosniff", "DAL_HTTP", func(f *planeCase) {
			for _, key := range []string{"dal", "head"} {
				delete(f.http[key]["response_headers"].(cpObject), "x-content-type-options")
			}
		}},
		{"head-headers", "DAL_HTTP", func(f *planeCase) { f.http["head"]["response_headers"].(cpObject)["content-length"] = "1" }},
		{"wrong-bytes", "DAL_HTTP", func(f *planeCase) {
			f.http["dal"]["response"] = strings.ReplaceAll(f.http["dal"]["response"].(string), f.cert, cpColon(f.apk))
		}},
		{"dal-redirect", "DAL_HTTP", func(f *planeCase) { f.http["dal"]["status"] = 302 }},
		{"wrong-manifest", "WEB_MANIFEST", func(f *planeCase) { f.http["manifest"]["response"] = "old" }},
		{"missing-shell", "OWNER_SHELL", func(f *planeCase) { f.http["shell"]["status"] = 503 }},
		{"denied-write-committed", "DENIED_WRITE", func(f *planeCase) { f.http["after-denials"]["response"] = f.http["after"]["response"] }},
		{"write-replay", "ACTION_REPLAY", func(f *planeCase) { f.doc["intent"] = true }},
		{"missing-action", "OWNER_WRITE", func(f *planeCase) { f.http["after"]["response"] = f.http["read"]["response"] }},
		{"owner-read", "OWNER_READ", func(f *planeCase) { f.http["read"]["status"] = 403 }},
		{"emulator", "PHYSICAL_DEVICE", func(f *planeCase) { f.phone["qemu"] = "1" }},
		{"unverified-link", "APP_LINKS", func(f *planeCase) {
			f.phone["links"] = strings.ReplaceAll(f.phone["links"].(string), "verified", "none")
		}},
		{"wrong-apk", "PHYSICAL_DEVICE", func(f *planeCase) { f.phone["apk"] = cpDigest("other") }},
		{"custom-tab-only", "PHONE_CHECKLIST", func(f *planeCase) { f.phone["checks"] = []string{"custom-tab-fallback"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cpFixture(t, false)
			tc.change(f)
			f.run(t, tc.code)
		})
	}
	for _, label := range []string{"/", "?", "?v=1", ".bak", "encoded", "method", "health", "mini", "missing-origin", "wrong-origin", "null", "csrf", "missing-site", "content"} {
		t.Run("unexpected-success-"+label, func(t *testing.T) {
			f := cpFixture(t, false)
			f.http[label]["status"] = 200
			code := "ROUTE_DENIAL"
			if f.http[label]["body"] != nil {
				code = "CSRF"
			}
			f.run(t, code)
		})
	}
}

func TestControlPlaneRollback(t *testing.T) {
	cpFixture(t, true).run(t, "")
	partial := cpFixture(t, true)
	for _, name := range []string{"rollback-start", "close-relay"} {
		partial.node(name, "hub")["serve"] = cpObject{}
	}
	partial.run(t, "")
	f := cpFixture(t, true)
	f.stages["close-relay"]["name"] = "restore"
	f.run(t, "STAGE_ORDER")
	f = cpFixture(t, true)
	f.stages["close-relay"]["hub"] = f.stages["rollback-start"]["hub"]
	f.run(t, "BIND_OR_ORDER")
	f = cpFixture(t, true)
	f.node("close-relay", "hub")["serve"] = cpObject{}
	f.run(t, "HUB_MAPPING")
	f = cpFixture(t, true)
	f.stages["unmap"]["worker"] = f.stages["restore"]["worker"]
	f.run(t, "BIND_OR_ORDER")
	f = cpFixture(t, true)
	f.node("restore", "worker")["manifest"] = f.plan["manifest"]
	f.run(t, "WEB_MANIFEST")
	f = cpFixture(t, true)
	f.node("restore", "worker")["coach"] = cpDigest("other")
	f.run(t, "WORKER_443")
}
