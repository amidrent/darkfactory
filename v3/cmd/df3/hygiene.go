package main

import (
	"bufio"
	"bytes"
	"context"
	"df3/internal/fault"
	"df3/internal/runtime"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var hunkHeaderPattern = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

type hygieneFinding struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Kind string `json:"kind"`
}

type hygieneReport struct {
	OK          bool             `json:"ok"`
	Repo        string           `json:"repo"`
	Modes       []string         `json:"modes"`
	Range       string           `json:"range,omitempty"`
	Hits        int              `json:"hits"`
	Allowlisted int              `json:"allowlisted,omitempty"`
	Findings    []hygieneFinding `json:"findings"`
}

type hygieneAllowlist struct {
	entries map[string]bool
}

func (a *hygieneAllowlist) allows(f hygieneFinding) bool {
	if a == nil || len(a.entries) == 0 {
		return false
	}
	if a.entries[fmt.Sprintf("%s:%d:%s", f.Path, f.Line, f.Kind)] {
		return true
	}
	if a.entries[fmt.Sprintf("%s:%d", f.Path, f.Line)] {
		return true
	}
	if a.entries[fmt.Sprintf("%s:%s", f.Path, f.Kind)] {
		return true
	}
	return a.entries[f.Path]
}

func loadHygieneAllowlist(path string) (*hygieneAllowlist, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fault.Wrap("HYGIENE_ALLOWLIST", "Provide a readable --allow-baseline-file path", err)
	}
	entries := map[string]bool{}
	scan := bufio.NewScanner(bytes.NewReader(raw))
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		entries[line] = true
	}
	if err := scan.Err(); err != nil {
		return nil, fault.Wrap("HYGIENE_ALLOWLIST", "Could not parse --allow-baseline-file", err)
	}
	return &hygieneAllowlist{entries: entries}, nil
}

func runHygieneCheck(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, "Usage: dfc hygiene-check --repo DIR [--range BASE..HEAD] [--worktree-delta] [--full-tree --allow-baseline-file PATH] [--json]")
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	fs := flag.NewFlagSet("hygiene-check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	repoDir := fs.String("repo", "", "target Git repository directory")
	commitRange := fs.String("range", "", "Git commit range BASE..HEAD")
	worktreeDelta := fs.Bool("worktree-delta", false, "scan uncommitted staged/unstaged diff and untracked files")
	fullTree := fs.Bool("full-tree", false, "scan all tracked files (requires --allow-baseline-file)")
	allowBaseline := fs.String("allow-baseline-file", "", "allowlist file for --full-tree baseline hits")
	asJSON := fs.Bool("json", false, "emit JSON report")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return fault.New("HYGIENE_FLAGS", "Use dfc hygiene-check --repo DIR [--range BASE..HEAD] [--worktree-delta] [--full-tree --allow-baseline-file PATH] [--json]")
	}
	if strings.TrimSpace(*repoDir) == "" {
		return fault.New("HYGIENE_FLAGS", "Specify --repo DIR")
	}
	if *commitRange == "" && !*worktreeDelta && !*fullTree {
		return fault.New("HYGIENE_FLAGS", "Select at least one mode: --range BASE..HEAD, --worktree-delta, or --full-tree")
	}
	if *fullTree && strings.TrimSpace(*allowBaseline) == "" {
		return fault.New("HYGIENE_FLAGS", "--full-tree requires --allow-baseline-file PATH")
	}
	if !*fullTree && strings.TrimSpace(*allowBaseline) != "" {
		return fault.New("HYGIENE_FLAGS", "Use --allow-baseline-file only with --full-tree")
	}

	absRepo, err := filepath.Abs(*repoDir)
	if err != nil {
		return fault.Wrap("HYGIENE_REPO", "Specify an existing Git repository for --repo", err)
	}
	repoTop, err := runtime.Git(absRepo, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(repoTop) == "" {
		return fault.New("HYGIENE_REPO", "Specify an existing Git repository for --repo")
	}

	var allow *hygieneAllowlist
	if *fullTree {
		allow, err = loadHygieneAllowlist(*allowBaseline)
		if err != nil {
			return err
		}
	}

	var modes []string
	var findings []hygieneFinding
	allowlisted := 0

	if *commitRange != "" {
		modes = append(modes, "range")
		rf, err := scanRange(repoTop, *commitRange)
		if err != nil {
			return err
		}
		findings = append(findings, rf...)
	}
	if *worktreeDelta {
		modes = append(modes, "worktree-delta")
		wf, err := scanWorktreeDelta(repoTop)
		if err != nil {
			return err
		}
		findings = append(findings, wf...)
	}
	if *fullTree {
		modes = append(modes, "full-tree")
		ff, skipped, err := scanFullTree(repoTop, allow)
		if err != nil {
			return err
		}
		findings = append(findings, ff...)
		allowlisted += skipped
	}

	findings = dedupeAndSortFindings(findings)
	if findings == nil {
		findings = []hygieneFinding{}
	}

	report := hygieneReport{
		OK:          len(findings) == 0,
		Repo:        repoTop,
		Modes:       modes,
		Range:       *commitRange,
		Hits:        len(findings),
		Allowlisted: allowlisted,
		Findings:    findings,
	}

	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else if len(findings) == 0 {
		if allowlisted > 0 {
			fmt.Fprintf(out, "hygiene-check: OK (0 hits, %d allowlisted)\n", allowlisted)
		} else {
			fmt.Fprintln(out, "hygiene-check: OK (0 hits)")
		}
	} else {
		for _, f := range findings {
			fmt.Fprintf(out, "%s:%d:%s\n", f.Path, f.Line, f.Kind)
		}
	}

	if len(findings) > 0 {
		return fault.New("HYGIENE_FAILED", fmt.Sprintf("Found %d hygiene finding(s)", len(findings)))
	}
	return nil
}

func scanRange(repoTop, rangeSpec string) ([]hygieneFinding, error) {
	parts := strings.Split(rangeSpec, "..")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" || strings.HasPrefix(parts[1], ".") {
		return nil, fault.New("HYGIENE_RANGE", "Use --range BASE..HEAD with two valid Git revisions")
	}
	baseSHA, err := runtime.Git(repoTop, "rev-parse", "--verify", parts[0]+"^{commit}")
	if err != nil {
		return nil, fault.New("HYGIENE_RANGE", "Base revision in --range could not be resolved")
	}
	headSHA, err := runtime.Git(repoTop, "rev-parse", "--verify", parts[1]+"^{commit}")
	if err != nil {
		return nil, fault.New("HYGIENE_RANGE", "Head revision in --range could not be resolved")
	}

	var inspectErr error
	if runtime.Clean(repoTop, headSHA) {
		inspectErr = runtime.Inspect(repoTop, baseSHA, headSHA)
	}

	var findings []hygieneFinding
	if baseSHA != headSHA {
		span := baseSHA + ".." + headSHA
		names, err := runtime.Git(repoTop, "log", "--format=", "--name-only", "--diff-filter=ACMRT", span, "--")
		if err != nil {
			return nil, fault.Wrap("HYGIENE_GIT", "Failed to list changed files in commit range", err)
		}
		for _, name := range strings.Split(names, "\n") {
			name = strings.TrimSpace(name)
			if name != "" && runtime.IsBundlePath(name) {
				findings = append(findings, hygieneFinding{Path: name, Line: 0, Kind: "bundle"})
			}
		}

		revs, err := runtime.Git(repoTop, "rev-list", span, "--")
		if err != nil {
			return nil, fault.Wrap("HYGIENE_GIT", "Failed to list commits in range", err)
		}
		for _, rev := range strings.Split(revs, "\n") {
			rev = strings.TrimSpace(rev)
			if rev == "" {
				continue
			}
			msg, err := runtime.Git(repoTop, "show", "-s", "--format=%B", rev)
			if err != nil {
				return nil, fault.Wrap("HYGIENE_GIT", "Failed to read commit message in range", err)
			}
			short := rev
			if len(short) > 12 {
				short = short[:12]
			}
			for idx, line := range strings.Split(msg, "\n") {
				for _, kind := range runtime.HygieneLine(line) {
					findings = append(findings, hygieneFinding{
						Path: "commit:" + short,
						Line: idx + 1,
						Kind: kind,
					})
				}
			}
		}

		diffText, err := runtime.Git(repoTop, "log", "--format=", "--no-color", "--no-show-signature",
			"--no-ext-diff", "--no-textconv", "--no-renames", "--diff-merges=first-parent",
			"--output-indicator-new=+", "-p", "-U0", span, "--")
		if err != nil {
			return nil, fault.Wrap("HYGIENE_GIT", "Failed to inspect commit diffs in range", err)
		}
		findings = append(findings, scanUnifiedDiff(diffText)...)
	}

	if inspectErr != nil && len(findings) == 0 {
		findings = append(findings, hygieneFinding{
			Path: ".",
			Line: 0,
			Kind: inspectFaultKind(inspectErr),
		})
	}
	return findings, nil
}

func scanWorktreeDelta(repoTop string) ([]hygieneFinding, error) {
	var findings []hygieneFinding

	for _, extra := range [][]string{nil, {"--cached"}} {
		nameArgs := append([]string{"diff"}, extra...)
		nameArgs = append(nameArgs, "--name-only", "--diff-filter=ACMRT", "--")
		names, err := runtime.Git(repoTop, nameArgs...)
		if err != nil {
			return nil, fault.Wrap("HYGIENE_GIT", "Failed to list worktree diff files", err)
		}
		for _, name := range strings.Split(names, "\n") {
			name = strings.TrimSpace(name)
			if name != "" && runtime.IsBundlePath(name) {
				findings = append(findings, hygieneFinding{Path: name, Line: 0, Kind: "bundle"})
			}
		}

		diffArgs := append([]string{"diff"}, extra...)
		diffArgs = append(diffArgs, "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames",
			"--output-indicator-new=+", "-U0", "--")
		diffText, err := runtime.Git(repoTop, diffArgs...)
		if err != nil {
			return nil, fault.Wrap("HYGIENE_GIT", "Failed to inspect worktree diff", err)
		}
		findings = append(findings, scanUnifiedDiff(diffText)...)
	}

	untrackedRaw, err := runtime.Git(repoTop, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fault.Wrap("HYGIENE_GIT", "Failed to list untracked files", err)
	}
	for _, rel := range strings.Split(untrackedRaw, "\x00") {
		if rel == "" || rel == ".git" || strings.HasPrefix(rel, ".git/") {
			continue
		}
		if runtime.IsBundlePath(rel) {
			findings = append(findings, hygieneFinding{Path: rel, Line: 0, Kind: "bundle"})
		}
		ff, err := scanHygieneFile(repoTop, rel)
		if err != nil {
			return nil, err
		}
		findings = append(findings, ff...)
	}
	return findings, nil
}

func scanFullTree(repoTop string, allow *hygieneAllowlist) ([]hygieneFinding, int, error) {
	trackedRaw, err := runtime.Git(repoTop, "ls-files", "-z")
	if err != nil {
		return nil, 0, fault.Wrap("HYGIENE_GIT", "Failed to list tracked files", err)
	}
	var findings []hygieneFinding
	allowlisted := 0
	for _, rel := range strings.Split(trackedRaw, "\x00") {
		if rel == "" {
			continue
		}
		if runtime.IsBundlePath(rel) {
			f := hygieneFinding{Path: rel, Line: 0, Kind: "bundle"}
			if allow.allows(f) {
				allowlisted++
			} else {
				findings = append(findings, f)
			}
		}
		ff, err := scanHygieneFile(repoTop, rel)
		if err != nil {
			return nil, 0, err
		}
		for _, f := range ff {
			if allow.allows(f) {
				allowlisted++
			} else {
				findings = append(findings, f)
			}
		}
	}
	return findings, allowlisted, nil
}

func scanHygieneFile(repoTop, rel string) ([]hygieneFinding, error) {
	full := filepath.Join(repoTop, filepath.FromSlash(rel))
	st, err := os.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fault.Wrap("HYGIENE_READ", "Failed to stat repository file", err)
	}
	if !st.Mode().IsRegular() {
		return nil, nil
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, fault.Wrap("HYGIENE_READ", "Failed to open repository file", err)
	}
	defer f.Close()

	var findings []hygieneFinding
	err = runtime.ScanHygieneContent(f, func(line int, kind string) error {
		// Tree scans skip binary blobs; Git diffs report binary changes.
		if kind != "binary" {
			findings = append(findings, hygieneFinding{Path: rel, Line: line, Kind: kind})
		}
		return nil
	})
	if err != nil {
		return nil, fault.Wrap("HYGIENE_READ", "Failed while scanning repository file", err)
	}
	return findings, nil
}

func scanUnifiedDiff(diffText string) []hygieneFinding {
	if diffText == "" {
		return nil
	}
	var findings []hygieneFinding
	currentFile := ""
	lineNo := 0
	inHunk := false

	scan := bufio.NewScanner(strings.NewReader(diffText))
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	for scan.Scan() {
		line := scan.Text()
		if strings.HasPrefix(line, "diff --git ") {
			inHunk = false
			currentFile = parseDiffGitPath(line)
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			inHunk = false
			target := strings.TrimPrefix(line, "+++ ")
			if target == "/dev/null" {
				currentFile = ""
			} else {
				currentFile = strings.TrimPrefix(target, "b/")
			}
			continue
		}
		if strings.HasPrefix(line, "--- ") {
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "Binary files ") {
			inHunk = false
			p := currentFile
			if p == "" {
				p = parseBinaryDiffPath(line)
			}
			if p != "" && !strings.Contains(line, " and /dev/null differ") {
				findings = append(findings, hygieneFinding{Path: p, Line: 0, Kind: "binary"})
			}
			continue
		}
		if m := hunkHeaderPattern.FindStringSubmatch(line); m != nil {
			n, err := strconv.Atoi(m[1])
			if err == nil {
				lineNo = n
				inHunk = true
			}
			continue
		}
		if !inHunk || currentFile == "" {
			continue
		}
		if strings.HasPrefix(line, "+") {
			text := strings.TrimPrefix(line, "+")
			for _, kind := range runtime.HygieneLine(text) {
				findings = append(findings, hygieneFinding{
					Path: currentFile,
					Line: lineNo,
					Kind: kind,
				})
			}
			lineNo++
		} else if strings.HasPrefix(line, " ") {
			lineNo++
		}
	}
	return findings
}

func parseDiffGitPath(header string) string {
	// Format: "diff --git a/<path> b/<path>" (core.quotePath=false, --no-renames)
	rest := strings.TrimPrefix(header, "diff --git ")
	idx := strings.LastIndex(rest, " b/")
	if idx < 0 {
		return ""
	}
	return rest[idx+3:]
}

func parseBinaryDiffPath(line string) string {
	// Format: "Binary files a/<path> and b/<path> differ" or "Binary files /dev/null and b/<path> differ"
	const marker = " and b/"
	idx := strings.Index(line, marker)
	if idx < 0 {
		return ""
	}
	rest := line[idx+len(marker):]
	return strings.TrimSuffix(rest, " differ")
}

func inspectFaultKind(err error) string {
	if f, ok := err.(*fault.Fault); ok && f.Code != "" {
		return strings.ToLower(f.Code)
	}
	return "inspect_failed"
}

func dedupeAndSortFindings(in []hygieneFinding) []hygieneFinding {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[hygieneFinding]bool, len(in))
	out := make([]hygieneFinding, 0, len(in))
	for _, f := range in {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}
