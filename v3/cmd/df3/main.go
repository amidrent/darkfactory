package main

import (
	"context"
	"crypto/subtle"
	_ "df3/cmd/df3/internal/agent"
	"df3/internal/api"
	"df3/internal/book"
	"df3/internal/bridge"
	"df3/internal/demo"
	"df3/internal/fault"
	"df3/internal/fleet"
	"df3/internal/htmlsnap"
	"df3/internal/notify"
	"df3/internal/runtime"
	"df3/internal/telemetry"
	"df3/web"
	"encoding/json"
	"flag"
	"fmt"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func envCompatStrict(primary, legacy string) (string, error) {
	pv := strings.TrimSpace(os.Getenv(primary))
	lv := strings.TrimSpace(os.Getenv(legacy))
	if pv != "" && lv != "" && subtle.ConstantTimeCompare([]byte(pv), []byte(lv)) != 1 {
		return "", fault.New("ENV_CONFLICT", fmt.Sprintf("Conflicting values set for %s and %s", primary, legacy))
	}
	if pv != "" {
		return pv, nil
	}
	return lv, nil
}

func parseMachineKeyJSON(raw string) (map[string]string, error) {
	var parsed map[string]string
	if json.Unmarshal([]byte(raw), &parsed) != nil || parsed == nil {
		return nil, fault.New("METER_KEYS", "Supply the machine key map as a JSON object")
	}
	out := make(map[string]string, len(parsed))
	for k, v := range parsed {
		mk := strings.TrimSpace(k)
		mv := strings.TrimSpace(v)
		if prev, exists := out[mk]; exists && subtle.ConstantTimeCompare([]byte(prev), []byte(mv)) != 1 {
			return nil, fault.New("METER_KEYS", "Conflicting machine keys configured in DF_MACHINE_KEYS and DF3_MACHINE_KEYS")
		}
		out[mk] = mv
	}
	return out, nil
}

func mergeEnvMachineKeys(primaryRaw, legacyRaw string) (map[string]string, error) {
	primaryRaw = strings.TrimSpace(primaryRaw)
	legacyRaw = strings.TrimSpace(legacyRaw)
	if primaryRaw == "" && legacyRaw == "" {
		return nil, nil
	}
	merged := map[string]string{}
	if primaryRaw != "" {
		primaryKeys, err := parseMachineKeyJSON(primaryRaw)
		if err != nil {
			return nil, err
		}
		for mk, mv := range primaryKeys {
			merged[mk] = mv
		}
	}
	if legacyRaw != "" {
		legacyKeys, err := parseMachineKeyJSON(legacyRaw)
		if err != nil {
			return nil, err
		}
		for mk, mv := range legacyKeys {
			if prev, exists := merged[mk]; exists && subtle.ConstantTimeCompare([]byte(prev), []byte(mv)) != 1 {
				return nil, fault.New("METER_KEYS", "Conflicting machine keys configured in DF_MACHINE_KEYS and DF3_MACHINE_KEYS")
			}
			merged[mk] = mv
		}
	}
	return merged, nil
}

func loadEnvMachineKeys() (map[string]string, error) {
	return mergeEnvMachineKeys(os.Getenv("DF_MACHINE_KEYS"), os.Getenv("DF3_MACHINE_KEYS"))
}

// Load the same strict fleet manifest used by the controller, without opening
// sites, executing probes, enrolling projects or taking any authority from it.
func bridgeTrackFleet(path string) ([]string, error) {
	invalid := fault.New("BRIDGE_FLEET", "Supply a private 0600 fleet with unambiguous project IDs")
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, invalid
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		return nil, invalid
	}
	var m manifest
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, invalid
	}
	projects := make([]string, 0, len(m.Projects))
	for _, e := range m.Projects {
		if e.Policy.Project != "" && e.Flat.Project != "" && e.Policy.Project != e.Flat.Project {
			return nil, invalid
		}
		projects = append(projects, e.policy().Project)
	}
	return projects, nil
}

func main() {
	if os.Args[0] == "/driver" {
		var seat runtime.Seat
		if len(os.Args) >= 3 {
			seat, _ = runtime.SeatFor(os.Args[1], os.Args[2])
		}
		if runtime.DriverWithSeat(context.Background(), seat, os.Stdin, os.Stdout, "/provider.sock") != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "serve" || os.Args[1] == "meter" || os.Args[1] == "tailnet-relay") {
		if os.Getenv("GOMAXPROCS") == "" {
			if os.Args[1] == "meter" {
				goruntime.GOMAXPROCS(1)
			} else {
				goruntime.GOMAXPROCS(2)
			}
		}
		if os.Getenv("GOMEMLIMIT") == "" {
			debug.SetMemoryLimit(9 << 20)
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		if err != errTrackReported {
			fmt.Fprintln(os.Stderr, "dfc", fault.Text(err, "COMMAND_FAILED · Check the selected command, enrollment and private Book permissions"))
		}
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string) error {
	return runWithOut(ctx, args, os.Stdout)
}

func runWithOut(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fault.New("CLI_COMMAND", "Choose a command with dfc --help")
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprintln(out, `Darkfactory
  dfc run --portfolio --fleet FLEET --book DB [--registry DOCS]
  dfc status --book DB [--project ID] [--existing-only] --json
  dfc scorecard [--book DB] [--window 24h|7d|30d|all] [--json]
  dfc request --write --book DB [--existing-only] --project ID --text TEXT --outcome TEXT [--profile quick|feature|hardened|research]
  dfc decide --write --book DB --owner-key-file PATH [--expected-env-file PATH] --project ID --kind spec_finding|urgent_fast_track [--case-id CASE] --ref REF --outcome approved|rejected|selected_option [--choice TEXT] --reason TEXT [--ttl 24h] [--json]
  dfc decide --write --book DB --owner-key-file PATH [--expected-env-file PATH] --revoke D_ID --reason TEXT [--json]
  dfc spec-review --book DB [--fleet PATH] --project ID --spec REL_PATH --plan REL_PATH [--tickets REL_PATH] [--case-id CASE_ID] [--previous-id SR_ID] --session-id ID [--session-log PATH] [--min-step N] [--author-family FAMILY] [--write] [--json]
  dfc enqueue --write --book DB [--fleet PATH] --project ID --plan-file PATH [--spec-review-id SR_ID | --fast-track --fast-track-reason TEXT [--urgent-decision-id D_ID]] [--request-id R_ID] [--json]
  dfc track start|finish --write --project ID --input - --json (--book DB --fleet PATH | --bridge URL --track-key-file FILE) [--spool-dir DIR]
  dfc track flush --write --json --spool-dir DIR (--bridge URL --track-key-file FILE | --book DB --fleet PATH)
  dfc serve [--demo] [--book DB] [--head-receipt PATH] [--addr 127.0.0.1:7313] [--write] [--meter-keys-file FILE] [--mini-only] [--mini-origin HTTPS_ORIGIN]
  dfc serve --book DB --tailnet-config FILE [--public-origin HTTPS_ORIGIN] [--tailscale-owner LOGIN] [--write]
  dfc serve --book DB --local-tailscale-addr 127.0.0.1:17313 [--local-tailscale-uid 0] --public-origin HTTPS_ORIGIN --tailscale-owner LOGIN [--write]
  dfc tailnet-relay --config FILE
  dfc meter [--url http://127.0.0.1:7313/api/sample] [--machine HOST] [--role ROLE] [--key-file FILE] [--interval 15s] [--once] [--spools-dir DIR] [--herdr]
  dfc bridge --book DB [--addr 127.0.0.1:18741] --token-file FILE [--write [--track-key-file FILE --fleet PATH] [--notify-webhook URL [--notify-webhook-token-file FILE]]]
  dfc import-fleet [--config FLEET] [--registry DOCS] [--board] (--dry-run | --write --book DB)
  dfc hygiene-check --repo DIR [--range BASE..HEAD] [--worktree-delta] [--full-tree --allow-baseline-file PATH] [--json]
  dfc book verify --book DB [--legacy] [--receipt PATH | --pin-receipt PATH] [--json]
  dfc milestone --phase M1|M2 --book DB --evidence FILE --json [--write]
  dfc snapshot (--demo | --book DB)
  dfc (run | tick | telegram | preference) --write --config CONFIG --book DB
  dfc agent --help

Tailnet (private 0600 JSON and absolute file paths outside Git)
  Both: origin, owner_login, hub_ip, worker_addr (IP:7313), cert_file, key_file, peer_cert_files (one PEM leaf per file, exact peer IP SAN)
  Rotation: [current, previous] peer files require overlap_until (RFC3339, at most 24h ahead)
  Worker: asset_links_file. Hub: listen (127.0.0.1:17314), serve_uid, serve_replaces_identity (verify before enabling)

From the assigned Herdr worktree
  dfc context --run ID
  dfc plan --run ID --steps-file FILE   (use - for stdin)
  dfc submit --run ID --sha SHA --evidence TEXT
  dfc verdict --run ID --verdict APPROVE|REQUEST_CHANGES|DEADLOCK|LIMIT [--finding TEXT]`)
		return nil
	case "context", "plan", "submit", "verdict":
		return submission(ctx, args)
	case "meter":
		return runMeter(ctx, args[1:])
	case "tailnet-relay":
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			return runWithOut(ctx, []string{"help"}, out)
		}
		return runTailnetRelay(ctx, args[1:])
	case "hygiene-check":
		return runHygieneCheck(ctx, args[1:], out)
	case "decide":
		return runDecide(ctx, args[1:], out)
	case "spec-review":
		return runSpecReview(ctx, args[1:], out)
	case "book":
		return runBook(ctx, args[1:], out)
	case "milestone":
		return runMilestone(ctx, args[1:], out)
	case "enqueue":
		return runEnqueue(ctx, args[1:], out)
	case "track":
		return runTrack(ctx, args[1:], os.Stdin, out, os.Stderr)
	case "scorecard":
		return runScorecard(ctx, args[1:], out)
	case "file-check", "batch", "status", "run", "request", "import-fleet", "snapshot", "serve", "bridge", "tick", "telegram", "preference":
	default:
		return fault.New("CLI_COMMAND", "Unknown command. Use dfc --help")
	}
	if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
		return runWithOut(ctx, []string{"help"}, out)
	}
	if args[0] == "file-check" {
		return runtime.FileCheck(args[1:], out)
	}
	if args[0] == "batch" && len(args) == 2 {
		return fault.Wrap("BATCH", "Check the run ticket, installed sandbox, tools and resources", runtime.Batch(ctx, args[1]))
	}
	home, _ := os.UserHomeDir()
	f := flag.NewFlagSet("dfc", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	fleetMode := f.Bool("portfolio", false, "shared portfolio scheduler")
	manifest := f.String("fleet", "", "fleet YAML")
	asJSON := f.Bool("json", false, "read-only status as JSON")
	db := f.String("book", "", "private database")
	headReceipt := f.String("head-receipt", "", "existing off-DB receipt for serve (DF_BOOK_HEAD_RECEIPT)")
	addr := f.String("addr", "", "loopback")
	tokenFile := f.String("token-file", "", "0600 bearer token file")
	var trackKeyFile string
	f.Func("track-key-file", "0600 v1 reporter grant for bridge POST /api/track", func(path string) error {
		if trackKeyFile != "" || strings.TrimSpace(path) == "" {
			return fault.New("BRIDGE_FLAGS", "Supply one private reporter grant")
		}
		trackKeyFile = path
		return nil
	})
	notifyWebhook := f.String("notify-webhook", "", "loopback webhook URL for factory event delivery")
	notifyWebhookTokenFile := f.String("notify-webhook-token-file", "", "0600 RFC 6750 auth file for webhook delivery")
	meterKeysFile := f.String("meter-keys-file", "", "0600 JSON/env machine HMAC keys file")
	seed := f.Bool("demo", false, "temporary demo")
	write := f.Bool("write", false, "explicit authority")
	existingOnly := f.Bool("existing-only", false, "require an already initialized Book without creating files or directories")
	mini := f.Bool("mini-only", false, "dedicated public router")
	miniOrigin := f.String("mini-origin", "", "public HTTPS origin for /miniapp/ only")
	var tailnet tailnetFlags
	if args[0] == "serve" {
		tailnet.register(f)
	}
	dry := f.Bool("dry-run", false, "no writes")
	board := f.Bool("board", false, "read open Board tasks")
	config := f.String("config", "", "enrollment file")
	registry := f.String("registry", filepath.Join(home, ".local/state/herdr-core/default/docs.json"), "Herdr docs")
	project := f.String("project", "", "project")
	text := f.String("text", "", "request")
	outcome := f.String("outcome", "", "acceptance")
	profile := f.String("profile", "", "execution profile (quick|feature|hardened|research)")
	if e := f.Parse(args[1:]); e != nil || f.NArg() != 0 {
		if args[0] == "serve" && e != nil && f.NArg() == 0 {
			switch args[len(args)-1] {
			case "--tailnet-config", "-tailnet-config", "--local-tailscale-addr", "-local-tailscale-addr", "--local-tailscale-uid", "-local-tailscale-uid":
				return errTailnetConfig
			case "--public-origin", "-public-origin", "--tailscale-owner", "-tailscale-owner":
				if len(tailnet.localAddrs) != 0 {
					return errTailnetConfig
				}
			}
		}
		return fault.New("CLI_FLAGS", "Unknown option or unexpected positional argument")
	}
	if (*dry || *board) && args[0] != "import-fleet" || *dry && *write {
		return fault.New("CLI_MODE", "Use --dry-run or --board only with import-fleet. Never combine --dry-run and --write")
	}
	if *tokenFile != "" && args[0] != "bridge" {
		return fault.New("CLI_MODE", "Use --token-file only with dfc bridge")
	}
	if trackKeyFile != "" && args[0] != "bridge" {
		return fault.New("CLI_MODE", "Use --track-key-file only with dfc bridge or dfc track")
	}
	if (*notifyWebhook != "" || *notifyWebhookTokenFile != "") && args[0] != "bridge" {
		return fault.New("CLI_MODE", "Use --notify-webhook and --notify-webhook-token-file only with dfc bridge")
	}
	if *meterKeysFile != "" && args[0] != "serve" {
		return fault.New("CLI_MODE", "Use --meter-keys-file only with dfc serve")
	}
	if *profile != "" && args[0] != "request" {
		return fault.New("CLI_MODE", "Use --profile only with dfc request")
	}
	visited := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { visited[fl.Name] = true })
	if visited["head-receipt"] && (args[0] != "serve" || strings.TrimSpace(*headReceipt) == "") {
		return fault.New("CLI_MODE", "Use --head-receipt PATH only with dfc serve --book DB")
	}
	var worker *tailnetEndpoint
	if args[0] == "serve" {
		if !visited["addr"] {
			*addr = "127.0.0.1:7313"
		}
		envMiniOrigin, err := envCompatStrict("DF_MINI_ORIGIN", "DF3_MINI_ORIGIN")
		if err != nil {
			return err
		}
		if !visited["mini-origin"] {
			*miniOrigin = envMiniOrigin
		}
		worker, err = tailnet.worker(*addr, *db != "" && !*mini && *miniOrigin == "" && envMiniOrigin == "")
		if err != nil {
			return err
		}
		if configured := os.Getenv("DF_BOOK_HEAD_RECEIPT"); configured != "" {
			if visited["head-receipt"] && *headReceipt != configured {
				return fault.New("ENV_CONFLICT", "Conflicting --head-receipt and DF_BOOK_HEAD_RECEIPT")
			}
			*headReceipt = configured
		}
		if *headReceipt != "" && *db == "" {
			return fault.New("BOOK_REQUIRED", "Supply --book for receipt verification")
		}
	}
	if visited["project"] && args[0] != "request" && args[0] != "status" {
		return fault.New("CLI_MODE", "Use --project only with dfc request or dfc status")
	}
	if *existingOnly && args[0] != "request" && args[0] != "status" {
		return fault.New("CLI_MODE", "Use --existing-only only with dfc request or dfc status")
	}
	if *existingOnly && *seed {
		return fault.New("CLI_MODE", "Never combine --existing-only with --demo")
	}
	if args[0] == "bridge" {
		if *db == "" || *tokenFile == "" || *seed || *fleetMode || *asJSON || *mini || *dry || *board || *config != "" || *project != "" || *text != "" || *outcome != "" {
			return fault.New("BRIDGE_FLAGS", "Use dfc bridge --book DB --token-file FILE; see dfc bridge --help for options")
		}
		if visited["fleet"] != (trackKeyFile != "") || trackKeyFile != "" && (!*write || strings.TrimSpace(*manifest) == "") {
			return fault.New("BRIDGE_FLAGS", "Reporting requires --write --track-key-file FILE --fleet PATH together")
		}
		listenAddr := *addr
		if listenAddr == "" {
			listenAddr = bridge.DefaultAddr
		}
		if err := bridge.ValidateAddr(listenAddr); err != nil {
			return err
		}
		tok, err := bridge.LoadToken(*tokenFile)
		if err != nil {
			return err
		}
		webhookTok, err := bridge.ValidateWebhookOptions(*write, *notifyWebhook, *notifyWebhookTokenFile)
		if err != nil {
			return err
		}
		app := bridge.Server{Token: tok, Host: listenAddr, Write: *write, AuthProbe: telemetry.ProbeLocalAuth, MemProbe: telemetry.Memory}
		openBook := book.Open
		if trackKeyFile != "" {
			projects, err := bridgeTrackFleet(*manifest)
			if err != nil {
				return err
			}
			if err := app.EnableTracking(trackKeyFile, projects); err != nil {
				return err
			}
			openBook = book.OpenExisting
		}
		var pump *bridge.WebhookPump
		if *write {
			liveBook, err := openBook(*db)
			if err != nil {
				return fault.Wrap("BOOK_OPEN", "Use a local 0700 directory and a regular 0600 database file", err)
			}
			defer liveBook.Close()
			app.Book = liveBook
			if *notifyWebhook != "" {
				pump, err = bridge.NewWebhookPump(bridge.WebhookConfig{
					Book:      liveBook,
					URL:       *notifyWebhook,
					AuthValue: webhookTok,
				})
				if err != nil {
					return err
				}
			}
		} else {
			if _, _, err := bridge.ReadOnlyState(ctx, *db); err != nil {
				return err
			}
			app.ReadOnlyPath = *db
		}
		ln, err := net.Listen("tcp", listenAddr)
		if err != nil {
			return fault.Wrap("BRIDGE_LISTEN", "Check loopback address and port availability", err)
		}
		pumpCtx, pumpCancel := context.WithCancel(ctx)
		var pumpDone chan struct{}
		if pump != nil {
			pumpDone = make(chan struct{})
			go func() {
				defer close(pumpDone)
				pump.Run(pumpCtx)
			}()
		}
		defer func() {
			pumpCancel()
			if pumpDone != nil {
				<-pumpDone
			}
		}()
		srv := http.Server{
			Handler:           app,
			ReadHeaderTimeout: 4 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       45 * time.Second,
			MaxHeaderBytes:    16384,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
		err = srv.Serve(ln)
		if err == http.ErrServerClosed {
			return nil
		}
		return fault.Wrap("BRIDGE_LISTEN", "Check loopback address and port availability", err)
	}
	if args[0] == "status" {
		if !*asJSON || *write || *seed || *fleetMode || *db == "" || visited["project"] && !book.Clean(*project) {
			return fault.New("STATUS_FLAGS", "Use dfc status --book PATH [--project ID] --json without --write")
		}
		return projectStatus(ctx, *db, *project, out)
	}
	if *asJSON || *fleetMode && (*manifest == "" || args[0] != "run" || *seed || *db == "" || *config != "") || !*fleetMode && *manifest != "" {
		return fault.New("FLEET_FLAGS", "Use dfc run --portfolio --fleet PATH --book PATH")
	}
	if args[0] == "import-fleet" {
		if *config == "" {
			*config = filepath.Join(home, ".config/darkfactory/fleet-projects.yaml")
		}
		var source fleet.Source
		if *board {
			source = fleet.Board
		}
		i, e := fleet.Load(*config, *registry, source)
		if e != nil {
			return fault.Wrap("FLEET_READ", "Check fleet YAML, Herdr spaces, policy bindings and the optional Board endpoint", e)
		}
		n := 0
		for _, rows := range i.Rows {
			n += len(rows)
		}
		pending := 0
		for _, p := range i.Projects {
			if p.Space == "" {
				pending++
				fmt.Fprintf(os.Stderr, "dfc HERDR_SPACE_PENDING · Fleet entry %d has no active space. Check the registry before enrollment\n", p.Rank)
			}
		}
		fmt.Fprintf(out, "projects=%d spaces=%d board=%t open=%d dry_run=%t pending=%d\n", len(i.Projects), len(i.Projects)-pending, *board, n, *dry, pending)
		if *dry {
			return nil
		}
		if !*write || *db == "" {
			return fault.New("IMPORT_FLAGS", "Choose --dry-run or use --write and an explicit --book")
		}
		b, e := book.Open(*db)
		if e != nil {
			return e
		}
		defer b.Close()
		return b.Change(0, "import", i.Apply)
	}
	var live, story *book.Book
	var err error
	if *db != "" {
		if *existingOnly || *headReceipt != "" {
			live, err = book.OpenExisting(*db)
		} else {
			live, err = book.Open(*db)
		}
		if err != nil {
			return fault.Wrap("BOOK_OPEN", "Use a local 0700 directory and a regular 0600 database file", err)
		}
		defer live.Close()
	}
	if *seed {
		tmp, e := os.MkdirTemp("", "df-demo-")
		if e != nil {
			return e
		}
		defer os.RemoveAll(tmp)
		story, e = book.Open(filepath.Join(tmp, "demo.db"))
		if e != nil {
			return e
		}
		defer story.Close()
		if e = demo.Seed(story); e != nil {
			return e
		}
	}
	b := live
	if *seed {
		b = story
	}
	if b == nil {
		return fault.New("BOOK_REQUIRED", "Select a private database with --book or use serve --demo")
	}
	if *fleetMode {
		return portfolio(ctx, b, *manifest, *registry)
	}
	switch args[0] {
	case "request":
		if !*write {
			return fault.New("REQUEST_WRITE", "Pass --write to record a new request")
		}
		if *profile != "" && !book.ValidProfile(*profile) {
			return fault.New("REQUEST_PROFILE", "Use --profile quick, feature, hardened or research")
		}
		return fault.Wrap("REQUEST_INTAKE", "Use an enrolled --project and nonempty --text and --outcome without private data", b.Change(0, "intake", func(x *book.Tx) error {
			proj := x.Projects[*project]
			if proj.ID == "" {
				return book.ErrDenied
			}
			prof, pErr := book.ResolveProfile(*profile, proj.DefaultProfile)
			if pErr != nil {
				return pErr
			}
			_, e := x.IntakeWithProfile(*project, *text, *outcome, "", prof, 3)
			return e
		}))
	case "snapshot":
		s, e := b.View(0)
		if e != nil {
			return e
		}
		at := time.Now().UnixMilli()
		if *seed {
			at = s.Last
		}
		return htmlsnap.Render(out, s, at)
	case "serve":
		key, err := envCompatStrict("DF_OWNER_KEY", "DF3_OWNER_KEY")
		if err != nil {
			return err
		}
		envMeterKeysFile, err := envCompatStrict("DF_METER_KEYS_FILE", "DF3_METER_KEYS_FILE")
		if err != nil {
			return err
		}
		envMachineKeys, err := loadEnvMachineKeys()
		if err != nil {
			return err
		}
		if *miniOrigin != "" && !api.ValidMiniOrigin(*miniOrigin) {
			return fault.New("MINI_ORIGIN", "Set --mini-origin or DF_MINI_ORIGIN to https://host with an optional port and no path")
		}
		owner, _ := strconv.ParseInt(os.Getenv("TELEGRAM_OWNER_USER_ID"), 10, 64)
		app := api.Server{Host: *addr, Assets: web.Assets(), Live: live, Demo: story, Write: *write, Secret: key, Token: os.Getenv("TELEGRAM_BOT_TOKEN"), Owner: owner, MiniOnly: *mini, MiniOrigin: *miniOrigin}
		if *write {
			keysPath := *meterKeysFile
			if keysPath == "" && !visited["meter-keys-file"] {
				keysPath = envMeterKeysFile
			}
			if keysPath != "" {
				loaded, kErr := telemetry.LoadKeysFile(keysPath)
				if kErr != nil {
					return kErr
				}
				app.MeterKeys = loaded
			}
			if len(envMachineKeys) > 0 {
				if app.MeterKeys == nil {
					app.MeterKeys = envMachineKeys
				} else {
					for k, v := range envMachineKeys {
						app.MeterKeys[k] = v
					}
				}
			}
		}
		local := &http.Server{
			Addr: *addr, Handler: &app, DisableGeneralOptionsHandler: true,
			ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 45 * time.Second, MaxHeaderBytes: 16384,
		}
		var srv serveListener = local
		if worker != nil {
			srv = worker.listeners(local, &app)
		}
		var reader serveReader
		if live != nil {
			reader = live
		}
		defer func() {
			if app.Telemetry != nil && app.Telemetry.Close() != nil {
				fmt.Fprintln(os.Stderr, "dfc TELEMETRY_UNAVAILABLE · Store close failed")
			}
		}()
		e := serveVerified(ctx, srv, reader, *headReceipt, func(state book.State) {
			// Do not create or trust a sibling before Book admission. Degraded
			// reads remain available; meter writes will fail closed with 503.
			path, err := telemetry.BookStorePath(live)
			if err == nil {
				app.Telemetry, err = telemetry.OpenForBook(path, state, *write && !*mini)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "dfc TELEMETRY_UNAVAILABLE · Serving Book without telemetry")
			}
		})
		if e == http.ErrServerClosed {
			return nil
		}
		if e == errTailnetConfig {
			return e
		}
		if code, _, known := bookVerifyCode(e); known {
			return fault.New(code, "Validate the Book before serving")
		}
		return fault.Wrap("SERVE_LISTEN", "Check the configured listener addresses and port availability", e)
	default:
		if !*write || *seed || *config == "" {
			return fault.New("CONTROLLER_FLAGS", "Use --write --book DB --config CONFIG for a single controller")
		}
		return controller(ctx, args[0], b, *config, *registry)
	}
}

type serveView interface {
	View(int64) (book.State, error)
}

type serveEvents interface {
	EventsSinceContext(context.Context, int64, int, int) (notify.Response, error)
}

type serveListener interface {
	ListenAndServe() error
	Close() error
}

type serveReader interface {
	serveView
	serveEvents
	ValidateCurrent(context.Context) error
	ValidateCurrentWithReceipt(context.Context, string) error
}

// Admission is synchronous. Neither a failed genesis/continuity check nor an
// unusable live projection or non-green proof may reach warmup or bind a port.
func serveVerified(ctx context.Context, srv serveListener, live serveReader, receipt string, onAdmission ...func(book.State)) error {
	var warmup serveEvents
	if live != nil {
		var err error
		if receipt == "" {
			err = live.ValidateCurrent(ctx)
		} else {
			err = live.ValidateCurrentWithReceipt(ctx, receipt)
		}
		if err != nil {
			return err
		}
		state, err := live.View(0)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("%w: %w", book.ErrBookStateMismatch, err)
		}
		if err := checkBookProofs(state); err != nil {
			return err
		}
		for _, setup := range onAdmission {
			setup(state)
		}
		// Admission already warmed View. Expose only the remaining cold
		// projection, not a second unchecked read of the live state.
		warmup = struct{ serveEvents }{live}
	} else if receipt != "" {
		return book.ErrBookChain
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return serveWithWarmup(ctx, srv, warmup)
}

// Warm the independent projections only after admission, without waiting for
// a first HTTP request whose deadline can be shorter than a cold event scan.
func serveWithWarmup(ctx context.Context, srv serveListener, cold serveEvents) error {
	ctx, cancel := context.WithCancel(ctx)
	var background sync.WaitGroup
	defer background.Wait() // View has no context variant; drain it before Book.Close
	defer cancel()          // also stop background work on bind failure
	background.Go(func() { <-ctx.Done(); srv.Close() })
	if view, ok := cold.(serveView); ok {
		background.Go(func() {
			if ctx.Err() == nil {
				_, _ = view.View(0)
			}
		})
	}
	if cold != nil {
		background.Go(func() { _, _ = cold.EventsSinceContext(ctx, 0, 0, 1) })
	}
	return srv.ListenAndServe()
}
