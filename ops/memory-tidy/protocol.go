package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Scan the entire input, not just the bullets selected for the provider.
var secret = regexp.MustCompile(strings.Join([]string{
	`-----BEGIN (?:[A-Z0-9-]+ )*PRIVATE KEY-----`,
	`(?i:\b(?:bearer|basic)\s+[\w.~+/=-]{4,})`,
	`://[^\s/@]+@`,
	`(?i:\b(?:[\w.-]+[_-])?(?:key|api[_-]?key|access[_-]?key|token|access[_-]?token|password|passwd|secret|client[_-]?secret)["']?\s*[:=]\s*["']?[^\s"',;]+)`,
	`\b(?:AIza|sk-|gh[pousr]_|github_pat_|glpat-|xox[baprs]-)[\w.-]{8,}`,
	`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`,
	`\beyJ[\w-]+\.[\w-]+\.[\w-]+`,
	`\b[0-9]{5,}:[\w-]{20,}`,
}, "|"))

var protected = regexp.MustCompile(`\bD-\d+\b|Hard Red Stop|\bNEVER\b|\bALWAYS\b|\[PINNED\]|\[OWNER\]`)
var topicPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

func keep(text string) bool { return protected.MatchString(text) }

type entry struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	Protected  bool   `json:"protected"`
	start, end int
}

// Keep byte offsets into the source. The final line delimiter isn't part of
// an ID, but it is part of the range moved. All gaps are immutable structure.
func parseEntries(data string) ([]entry, bool) {
	var entries []entry
	offset, active := 0, false
	for line := range strings.Lines(data) {
		end := offset + len(line)
		switch {
		case strings.HasPrefix(line, "- "):
			entries = append(entries, entry{start: offset, end: end})
			active = true
		case active && (line[0] == ' ' || line[0] == '\t') && strings.TrimSpace(line) != "":
			entries[len(entries)-1].end = end
		default:
			active = false
		}
		offset = end
	}
	lines := 0
	for i := range entries {
		e := &entries[i]
		e.Text = strings.TrimSuffix(strings.TrimSuffix(data[e.start:e.end], "\n"), "\r")
		e.ID = fmt.Sprintf("E%d#%s", i+1, digest(e.Text)[:6])
		e.Protected = keep(e.Text)
		if e.Protected {
			lines += 1 + strings.Count(e.Text, "\n")
		}
	}
	return entries, lines > 80
}

func caps(n int) (removed, demoted int) {
	if n <= 5 {
		return 0, 0
	}
	return max(2, n*15/100), max(2, n/4)
}

type operation struct {
	Op      string   `json:"op"`
	Entries []string `json:"entries"`
	Keep    string   `json:"keep"`
	Entry   string   `json:"entry"`
	Reason  string   `json:"reason"`
	Topic   string   `json:"topic"`
}

// Each variant has exactly three required members. json/v2 also rejects
// duplicate keys, case variants, invalid UTF-8 and additional JSON values.
func decodeOp(raw jsontext.Value) (operation, error) {
	var op operation
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 3 || json.Unmarshal(raw, &op, json.RejectUnknownMembers(true)) != nil {
		return op, errProvider
	}
	return op.checked()
}

func (op operation) checked() (operation, error) {
	switch op.Op {
	case "merge":
		if len(op.Entries) < 2 || !slices.Contains(op.Entries, op.Keep) {
			return op, errProvider
		}
	case "retire":
		switch op.Reason {
		case "stale", "done", "superseded", "duplicate":
			op.Entries = []string{op.Entry}
		default:
			return op, errProvider
		}
	case "demote":
		if len(op.Entries) == 0 || !topicPattern.MatchString(op.Topic) {
			return op, errProvider
		}
	default:
		return op, errProvider
	}
	return op, nil
}

type plan struct {
	moves            map[string]string
	removed, demoted int
}

func validateProposal(raw string, entries []entry) (plan, error) {
	var proposal struct {
		Ops []jsontext.Value `json:"ops"`
	}
	if json.Unmarshal([]byte(raw), &proposal, json.RejectUnknownMembers(true)) != nil || proposal.Ops == nil {
		return plan{}, errProvider
	}
	available := make(map[string]bool, len(entries))
	for _, e := range entries {
		available[e.ID] = !e.Protected
	}
	p := plan{moves: make(map[string]string)}
	for _, rawOp := range proposal.Ops {
		op, err := decodeOp(rawOp)
		if err != nil {
			return plan{}, err
		}
		if err := p.consume(op, available); err != nil {
			return plan{}, err
		}
	}
	removed, demoted := caps(len(entries))
	if p.removed > removed || p.demoted > demoted {
		return plan{}, errProvider
	}
	return p, nil
}

func (p *plan) consume(op operation, available map[string]bool) error {
	for _, id := range op.Entries {
		if !available[id] {
			return errProvider
		}
		delete(available, id)
		switch {
		case op.Op == "merge" && id == op.Keep:
			// Consumed exactly once, but remains verbatim in the source.
		case op.Op == "demote":
			p.moves[id] = memoryDir + "/" + op.Topic + ".md"
			p.demoted++
		default:
			p.moves[id] = archiveName
			p.removed++
		}
	}
	return nil
}

func (p plan) render(data string, entries []entry) (string, map[string]string) {
	var post strings.Builder
	blocks := make(map[string]string)
	cursor := 0
	for _, e := range entries {
		if file, ok := p.moves[e.ID]; ok {
			post.WriteString(data[cursor:e.start])
			blocks[file] += data[e.start:e.end]
			cursor = e.end
		}
	}
	post.WriteString(data[cursor:])
	return post.String(), blocks
}

func (j *job) tidy(pre snapshot, dry bool) (string, error) {
	entries, overflow := parseEntries(pre.data)
	j.TotalEntries, j.ProtectedOverflow = len(entries), overflow
	j.PreSHA, j.PostSHA = pre.hash, pre.hash
	raw, err := j.cfg.propose(entries)
	if err != nil {
		return "", err
	}
	p, err := validateProposal(raw, entries)
	if err != nil {
		return "", err
	}
	j.TotalRemoved, j.TotalDemoted = p.removed, p.demoted
	post, blocks := p.render(pre.data, entries)
	j.PostSHA = digest(post)
	frames, err := j.prepareFrames(blocks)
	if err != nil {
		return "", err
	}
	if dry {
		return "dry_run", nil
	}
	if len(frames) == 0 {
		return "noop", nil
	}
	return "ok", j.commit(pre, post, frames)
}

// One frame per distinct destination, in source order within each file.
type frameRef struct {
	File     string `json:"file"`
	BlockSHA string `json:"block_sha256"`
}

type frame struct {
	frameRef
	before  version
	content string
}

func begin(id string) string     { return "<!-- tidy-run:" + id + ":begin -->\n" }
func end(id, hash string) string { return "<!-- tidy-run:" + id + ":end sha256=" + hash + " -->\n" }

func (f frame) framed(id string) string {
	return begin(id) + f.content + "\n" + end(id, f.BlockSHA)
}

func validTopic(file string) bool {
	name, ok := strings.CutPrefix(file, memoryDir+"/")
	topic, ext := strings.CutSuffix(name, ".md")
	return ok && ext && topicPattern.MatchString(topic)
}

func (j *job) destination(file string, create bool, fn func(*directory, string) error) error {
	if file == archiveName {
		return fn(j.directory, archiveName)
	}
	if !validTopic(file) {
		return errUnsafe
	}
	memory, err := j.child(memoryDir, create, true)
	if !create && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer memory.Close()
	return fn(memory, filepath.Base(file))
}

func (j *job) prepareFrames(blocks map[string]string) ([]frame, error) {
	var frames []frame
	for _, file := range slices.Sorted(maps.Keys(blocks)) {
		content := strings.TrimSuffix(blocks[file], "\n")
		f := frame{frameRef: frameRef{file, digest(content)}, content: content}
		err := j.destination(file, false, func(d *directory, name string) error {
			s, err := d.optional(name)
			f.before = s.version
			return err
		})
		if err != nil {
			return nil, err
		}
		if f.before.identity != j.outputs[file] {
			return nil, errUnsafe
		}
		frames = append(frames, f)
	}
	return frames, nil
}

func (j *job) writeFrames(frames []frame) error {
	for _, f := range frames {
		err := j.destination(f.File, true, func(d *directory, name string) error {
			return d.appendSync(name, f.before, f.framed(j.RunID))
		})
		if err != nil {
			return err
		}
	}
	if err := j.cfg.event("after_frames", j.Target); err != nil {
		return err
	}
	for _, f := range frames {
		if err := j.verifyFrame(f); err != nil {
			return err
		}
	}
	return nil
}

func (j *job) verifyFrame(f frame) error {
	verified := false
	err := j.destination(f.File, false, func(d *directory, name string) error {
		s, err := d.read(name)
		if err != nil || int64(len(s.data)) < f.before.size {
			return errUnsafe
		}
		prefix, block := s.data[:f.before.size], s.data[f.before.size:]
		if f.before.hash != "" && digest(prefix) != f.before.hash {
			return errUnsafe
		}
		if block != f.framed(j.RunID) {
			return errUnsafe
		}
		payload := block[len(begin(j.RunID)) : len(block)-len(end(j.RunID, f.BlockSHA))-1]
		verified = digest(payload) == f.BlockSHA
		return nil
	})
	if err != nil || !verified {
		return errUnsafe
	}
	return nil
}

type receiptFiles struct {
	ReceiptPath     string     `json:"receipt_path"`
	ArchiveFile     string     `json:"archive_file"`
	ArchiveBlockSHA string     `json:"archive_block_sha256"`
	DemoteTargets   []frameRef `json:"demote_targets"`
}

// Prefix lengths also allow recovery of a short write within the opening
// marker itself, without guessing whether a pre-existing suffix belongs to us.
type transaction struct {
	summary
	receiptFiles
	PrefixLengths []int64 `json:"prefix_lengths,omitempty"`
}

func (tx transaction) name() string { return ".tidy-tx-" + tx.RunID + ".json" }

func (j *job) journal(frames []frame) transaction {
	tx := transaction{summary: j.summary}
	tx.ReceiptPath, tx.ArchiveFile = j.cfg.receiptPath(), archiveName
	for _, f := range frames {
		tx.PrefixLengths = append(tx.PrefixLengths, f.before.size)
		if f.File == archiveName {
			tx.ArchiveBlockSHA = f.BlockSHA
		} else {
			tx.DemoteTargets = append(tx.DemoteTargets, f.frameRef)
		}
	}
	return tx
}

func (j *job) backup(pre snapshot) error {
	d, err := j.child(backupDir, true, true)
	if err != nil {
		return err
	}
	defer d.Close()
	name := "LESSONS." + j.RunID + ".bak"
	if err := d.appendSync(name, version{}, pre.data); err != nil {
		return err
	}
	check, err := d.read(name)
	if err != nil || check.hash != pre.hash {
		return errUnsafe
	}
	return j.cfg.event("after_backup", j.Target)
}

func (j *job) publish(tx transaction) (version, error) {
	data, err := json.Marshal(tx)
	if err != nil {
		return version{}, errUnsafe
	}
	// Publish the fully synced journal atomically, never a partial JSON file.
	if err := j.replace(tx.name(), j.RunID, version{}, string(data)); err != nil {
		return version{}, err
	}
	check, err := j.read(tx.name())
	if err != nil || check.data != string(data) {
		return version{}, errUnsafe
	}
	return check.version, j.cfg.event("after_journal", j.Target)
}

func (j *job) commit(pre snapshot, post string, frames []frame) error {
	if err := j.compare(sourceName, pre.version); err != nil {
		return err
	}
	if err := j.backup(pre); err != nil {
		return err
	}
	tx := j.journal(frames)
	published, err := j.publish(tx)
	if err != nil {
		return err
	}
	if err := j.writeFrames(frames); err != nil {
		return err
	}
	if err := j.replace(sourceName, j.RunID, pre.version, post); err != nil {
		return err
	}
	if err := j.cfg.event("after_rename", j.Target); err != nil {
		return err
	}
	if _, err := j.reconcile(tx, false); err != nil {
		return err
	}
	if err := j.cfg.event("after_receipt", j.Target); err != nil {
		return err
	}
	return j.remove(tx.name(), published)
}

var txPattern = regexp.MustCompile(`^\.tidy-tx-[A-Za-z0-9_-]+\.json$`)
var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (j *job) pending() ([]string, error) {
	names, err := j.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var pending []string
	for _, name := range names {
		if !strings.HasPrefix(name, ".tidy-tx-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if !txPattern.MatchString(name) {
			return nil, errUnsafe
		}
		f, err := j.open(name, syscall.O_RDONLY)
		if err != nil {
			return nil, err
		}
		f.Close()
		pending = append(pending, name)
	}
	slices.Sort(pending)
	return pending, nil
}

func (tx transaction) refs() []frameRef {
	if tx.ArchiveBlockSHA == "" {
		return tx.DemoteTargets
	}
	return append([]frameRef{{tx.ArchiveFile, tx.ArchiveBlockSHA}}, tx.DemoteTargets...)
}

func (j *job) validJournal(name string, tx transaction) bool {
	if name != tx.name() || tx.Target != j.Target || tx.HostRole != j.HostRole || tx.ReceiptPath != j.cfg.receiptPath() {
		return false
	}
	if !hashPattern.MatchString(tx.PreSHA) || !hashPattern.MatchString(tx.PostSHA) || tx.PreSHA == tx.PostSHA {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, tx.StartedUTC); err != nil {
		return false
	}
	return tx.validFiles() && tx.validCounts()
}

func (tx transaction) validFiles() bool {
	if tx.ArchiveFile != archiveName || (tx.ArchiveBlockSHA != "" && !hashPattern.MatchString(tx.ArchiveBlockSHA)) {
		return false
	}
	seen := map[string]bool{}
	for _, ref := range tx.DemoteTargets {
		if !validTopic(ref.File) || seen[ref.File] || !hashPattern.MatchString(ref.BlockSHA) {
			return false
		}
		seen[ref.File] = true
	}
	return len(tx.PrefixLengths) == 0 || len(tx.PrefixLengths) == len(tx.refs()) && slices.Min(tx.PrefixLengths) >= 0
}

func (tx transaction) validCounts() bool {
	removed, demoted := caps(tx.TotalEntries)
	if tx.TotalRemoved < 0 || tx.TotalRemoved > removed || tx.TotalDemoted < 0 || tx.TotalDemoted > demoted {
		return false
	}
	if (tx.TotalRemoved > 0) != (tx.ArchiveBlockSHA != "") || (tx.TotalDemoted > 0) != (len(tx.DemoteTargets) > 0) {
		return false
	}
	return tx.TotalDemoted >= len(tx.DemoteTargets) && tx.TotalRemoved+tx.TotalDemoted > 0
}

func (j *job) recover() error {
	names, err := j.pending()
	if err != nil {
		return err
	}
	// Validate every stored destination before acting on any journal.
	type pendingTx struct {
		tx      transaction
		version version
	}
	var pending []pendingTx
	for _, name := range names {
		s, err := j.read(name)
		if err != nil {
			return err
		}
		var tx transaction
		if json.Unmarshal([]byte(s.data), &tx, json.RejectUnknownMembers(true)) != nil || !j.validJournal(name, tx) {
			return errUnsafe
		}
		pending = append(pending, pendingTx{tx, s.version})
	}
	for _, p := range pending {
		rollback, err := j.reconcile(p.tx, true)
		if err != nil {
			return err
		}
		if rollback {
			if err := j.rollback(p.tx); err != nil {
				return err
			}
		}
		if err := j.remove(p.tx.name(), p.version); err != nil {
			return err
		}
	}
	return nil
}

func (j *job) rollback(tx transaction) error {
	for i, ref := range tx.refs() {
		err := j.destination(ref.File, false, func(d *directory, name string) error {
			s, err := d.optional(name)
			if err != nil {
				return err
			}
			data := tx.withoutFrame(s.data, ref, i)
			if data == s.data {
				return nil
			}
			return d.replace(name, randomID(), s.version, data)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (tx transaction) withoutFrame(data string, ref frameRef, i int) string {
	start, finish := begin(tx.RunID), end(tx.RunID, ref.BlockSHA)
	offset := int64(strings.Index(data, start))
	if len(tx.PrefixLengths) > i {
		offset = tx.PrefixLengths[i]
	}
	if offset < 0 || offset >= int64(len(data)) {
		return data
	}
	before, tail := data[:offset], data[offset:]
	if strings.HasPrefix(start, tail) {
		return before // short write within the begin marker
	}
	if !strings.HasPrefix(tail, start) {
		return data
	}
	_, after, _ := strings.Cut(tail, finish)
	return before + after // incomplete frame ends at EOF
}

// The receipt lock is always nested inside the target lock. Its lifetime
// includes repair, lookup and durability, but not rollback or journal removal.
func (j *job) reconcile(tx transaction, recovering bool) (rollback bool, err error) {
	d, err := j.cfg.openDir(filepath.Dir(j.cfg.receiptPath()), true, true)
	if err != nil {
		return false, err
	}
	defer d.Close()
	lock, err := d.lock(receiptLock)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if tx.ReceiptPath != j.cfg.receiptPath() {
		return false, errUnsafe
	}
	s, err := d.repairReceipts()
	if err != nil {
		return false, err
	}
	return j.record(d, tx, s, recovering)
}

func (j *job) record(d *directory, tx transaction, s snapshot, recovering bool) (bool, error) {
	found, err := recorded(s.data, tx.RunID)
	if err != nil {
		return false, err
	}
	if found {
		// Boundary 3: even a complete line may still only be in page cache.
		return false, d.syncReceipt(s.version)
	}
	if recovering {
		current, err := j.optional(sourceName)
		if err != nil {
			return false, err
		}
		switch current.hash {
		case tx.PreSHA:
			return true, nil // Boundary 1: only a proven pre-swap may roll back.
		case tx.PostSHA:
			// Boundary 2: finish any interrupted rename fence. Never replay frames.
			if err := j.cfg.sync(j.File); err != nil {
				return false, err
			}
		default:
			return false, errDiverged
		}
	}
	line, err := json.Marshal(struct {
		result
		receiptFiles
	}{tx.result(j.cfg.Hostname, "ok"), tx.receiptFiles})
	if err != nil {
		return false, errUnsafe
	}
	return false, d.appendSync(receiptName, s.version, string(line)+"\n")
}

func (d *directory) repairReceipts() (snapshot, error) {
	s, err := d.optional(receiptName)
	if err != nil || s.data == "" {
		return s, err
	}
	line := strings.TrimSuffix(s.data, "\n")
	last := strings.LastIndexByte(line, '\n') + 1
	if len(line) < len(s.data) && jsontext.Value(line[last:]).IsValid() {
		return s, nil
	}
	if err := d.replace(receiptName, randomID(), s.version, s.data[:last]); err != nil {
		return snapshot{}, err
	}
	return d.read(receiptName)
}

func recorded(data, id string) (bool, error) {
	for line := range strings.Lines(data) {
		var row struct {
			RunID string `json:"run_id"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			return false, errUnsafe
		}
		if row.RunID == id {
			return true, nil
		}
	}
	return false, nil
}

func (d *directory) syncReceipt(want version) error {
	f, err := d.open(receiptName, syscall.O_RDWR)
	if err != nil {
		return err
	}
	defer f.Close()
	cur, err := readFile(f)
	if err != nil || cur.version != want {
		return errUnsafe
	}
	if err := d.cfg.sync(f); err != nil {
		return err
	}
	if err := d.verifyName(receiptName, f); err != nil {
		return err
	}
	return d.cfg.sync(d.File)
}
