package book

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

func init() { migrationTypes["Milestones"] = "book.Milestone" }

// A signature authenticates the whole matrix, not a caller-supplied count.
// These are references to private receipts, never the receipts or their paths.
type MilestoneCheck struct {
	Name       string `json:"name"`
	Passed     bool   `json:"passed"`
	SHA256     string `json:"sha256"`
	RunID      string `json:"run_id,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty,omitzero"`
}

type MilestoneArtifact struct {
	Project        string `json:"project"`
	ProofID        string `json:"proof_id"`
	SHA            string `json:"sha"`
	ManifestSHA256 string `json:"manifest_sha256"`
	DiffSHA256     string `json:"diff_sha256"`
	BeforeSHA256   string `json:"before_sha256"`
	AfterSHA256    string `json:"after_sha256"`
	Delivery       string `json:"delivery"`
	DeliverySHA256 string `json:"delivery_sha256"`
	RollbackSHA256 string `json:"rollback_sha256"`
	OwnerSHA256    string `json:"owner_sha256"`
}

// MilestoneHost is the sanitized df-fleet-acceptance.v1 row. Only logical
// slots and receipt references belong here, never host identities or MACs.
type MilestoneHost struct {
	ID         string   `json:"id"`
	ObservedAt [2]int64 `json:"observedAt"`
	Units      int      `json:"units"`
	Timers     int      `json:"timers"`
	SHA256     string   `json:"sha256"`
}

type MilestoneManifest struct {
	Phase        string              `json:"phase"`
	SourceHead   string              `json:"source_head"`
	BuildSHA     string              `json:"build_sha"`
	ProofIDs     []string            `json:"proof_ids"`
	Checks       []MilestoneCheck    `json:"checks"`
	Artifacts    []MilestoneArtifact `json:"artifacts"`
	Hosts        []MilestoneHost     `json:"hosts"`
	ObservedAtMS int64               `json:"observed_at_ms"`
}

type Milestone struct {
	ID string
	MilestoneManifest
	ManifestSHA256 string `json:"manifest_sha256"`
	SignerKey      string `json:"signer_key"`
	Signature      string `json:"signature"`
	AtMS           int64  `json:"at_ms"`
}

func cloneMilestone(m Milestone) Milestone {
	m.ProofIDs = slices.Clone(m.ProofIDs)
	m.Checks = slices.Clone(m.Checks)
	m.Artifacts = slices.Clone(m.Artifacts)
	m.Hosts = slices.Clone(m.Hosts)
	return m
}

const milestoneDomain = "dfc/milestone/v1\n"

// SigningBytes is the versioned Ed25519 message. All members are bounded
// ASCII scalars or ordered arrays; there are no maps or floating-point values.
func (m MilestoneManifest) SigningBytes() []byte {
	p, _ := json.Marshal(m)
	return append([]byte(milestoneDomain), p...)
}

func manifestDigest(message []byte) string {
	digest := sha256.Sum256(message[len(milestoneDomain):])
	return hex.EncodeToString(digest[:])
}

// NewMilestone takes the key from the operator's independent trust store,
// never from the evidence. Replay verifies the stored signature without I/O.
func NewMilestone(manifest MilestoneManifest, pinnedKey, signature string) (Milestone, error) {
	m := Milestone{MilestoneManifest: manifest, SignerKey: pinnedKey, Signature: signature,
		ManifestSHA256: manifestDigest(manifest.SigningBytes())}
	m.ID = m.Phase + ":" + m.ManifestSHA256
	if !m.validSeal() {
		return Milestone{}, ErrDenied
	}
	return cloneMilestone(m), nil
}

var milestoneCheckName = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

func (m Milestone) validSeal() bool {
	if m.Phase != "M1" && m.Phase != "M2" || m.ID != m.Phase+":"+m.ManifestSHA256 ||
		!releaseDigest(m.SourceHead) || !releaseSHA(m.BuildSHA) || m.ObservedAtMS <= 0 ||
		len(m.ProofIDs) != 10 || len(m.Artifacts) != 10 || len(m.Hosts) != 4 || len(m.Checks) == 0 || len(m.Checks) > 128 ||
		!releaseDigest(m.SignerKey) || len(m.Signature) != 2*ed25519.SignatureSize || strings.ToLower(m.Signature) != m.Signature {
		return false
	}
	key, _ := hex.DecodeString(m.SignerKey)
	sig, err := hex.DecodeString(m.Signature)
	msg := m.SigningBytes()
	if err != nil || manifestDigest(msg) != m.ManifestSHA256 || !ed25519.Verify(key, msg, sig) {
		return false
	}
	seen := map[string]bool{}
	unique := func(id string) bool {
		if id == "" || seen[id] {
			return false
		}
		seen[id] = true
		return true
	}
	for _, c := range m.Checks {
		if !c.Passed || !milestoneCheckName.MatchString(c.Name) || !unique(c.Name) || !releaseDigest(c.SHA256) || !unique(c.SHA256) ||
			c.RunID != "" && (!releaseID.MatchString(c.RunID) || !unique(c.RunID)) || c.DurationMS < 0 {
			return false
		}
	}
	for i, a := range m.Artifacts {
		if _, ok := parseSeqID("P", a.ProofID); !ok || a.ProofID != m.ProofIDs[i] || !unique(a.ProofID) ||
			!releaseID.MatchString(a.Project) || !unique(a.Project) || !releaseSHA(a.SHA) || !releaseDigest(a.ManifestSHA256) ||
			a.Delivery != "native" && a.Delivery != "local_locked" {
			return false
		}
		for _, hash := range []string{a.DiffSHA256, a.BeforeSHA256, a.AfterSHA256, a.DeliverySHA256, a.RollbackSHA256, a.OwnerSHA256} {
			if !releaseDigest(hash) || !unique(hash) {
				return false
			}
		}
	}
	for i, slot := range [...]string{"hub", "worker", "peer-1", "peer-2"} {
		h := m.Hosts[i]
		if h.ID != slot || h.Timers < 1 || h.Units <= h.Timers || !releaseDigest(h.SHA256) || !unique(h.SHA256) ||
			h.ObservedAt[0] <= 0 || h.ObservedAt[0] >= h.ObservedAt[1] || h.ObservedAt[1] > m.ObservedAtMS {
			return false
		}
	}
	return true
}

func (m Milestone) CheckDigest(name string) string {
	for _, c := range m.Checks {
		if c.Name == name {
			return c.SHA256
		}
	}
	return ""
}

func (s State) MilestoneFor(phase string) (Milestone, bool) {
	for _, m := range s.Milestones {
		if m.Phase == phase {
			return cloneMilestone(m), true
		}
	}
	return Milestone{}, false
}

// Duplicate delivery is allowed even after the head advances or the signed
// observation expires. The Book-assigned timestamp is not part of the input.
func (m Milestone) SameSeal(old Milestone) bool {
	if m.AtMS == 0 {
		m.AtMS = old.AtMS
	}
	return reflect.DeepEqual(m, old)
}

func (m Milestone) Fresh(last, at int64) bool {
	const maxAge = int64(15 * time.Minute / time.Millisecond)
	if m.ObservedAtMS < last || m.ObservedAtMS > at || at-m.ObservedAtMS > maxAge {
		return false
	}
	for _, host := range m.Hosts {
		if at-host.ObservedAt[0] > (8*24*time.Hour).Milliseconds() || at-host.ObservedAt[1] > maxAge {
			return false
		}
	}
	return true
}

// Validate against the real prefix on replay as well as on write. Higher
// layers additionally verify release.Green and the off-Book acceptance pin.
func validMilestone(s State, id string, m Milestone) bool {
	if id != m.ID || m.AtMS <= s.Last || !m.Fresh(s.Last, m.AtMS) || !m.validSeal() || m.CheckDigest("book.verify") == "" {
		return false
	}
	for _, a := range m.Artifacts {
		p := s.Proofs[a.ProofID]
		t := s.Tasks[p.Task]
		if p.ID != a.ProofID || p.At <= 0 || p.At > m.ObservedAtMS || p.SHA != a.SHA || p.ManifestSHA256 != a.ManifestSHA256 ||
			t.ID != p.Task || t.Project != a.Project || s.Projects[a.Project].ID != a.Project {
			return false
		}
	}
	if m.Phase == "M1" {
		return len(s.Milestones) == 0 && m.CheckDigest("m1.seal") == ""
	}
	prev, ok := s.MilestoneFor("M1")
	return ok && len(s.Milestones) == 1 && prev.AtMS > 0 && prev.AtMS <= s.Last && m.ObservedAtMS > prev.AtMS &&
		prev.SignerKey == m.SignerKey && prev.ManifestSHA256 == m.CheckDigest("m1.seal") && prev.validSeal()
}

func validMilestoneProjection(s State) bool {
	prefix := s
	prefix.Last, prefix.Milestones = 0, nil
	for _, mark := range s.History {
		if mark.Kind == "milestone" {
			m, ok := s.Milestones[mark.ID]
			if !ok || m.AtMS != mark.At || !validMilestone(prefix, mark.ID, m) {
				return false
			}
			put(&prefix.Milestones, mark.ID, m)
		}
		prefix.Last = mark.At
	}
	return len(prefix.Milestones) == len(s.Milestones)
}

// MilestoneSource reconstructs the exact signed prefix of an already verified
// seal. A later release, review or tracking turn must not be used to satisfy
// (or invalidate) a prior phase. Use the same fenced read-only driver as Verify.
func MilestoneSource(ctx context.Context, path string, seal Milestone) (State, error) {
	abs, err := filepath.Abs(path)
	if err != nil || seal.AtMS <= 1 {
		return State{}, ErrDenied
	}
	dir, err := validateReadDirPath(filepath.Dir(abs), nil)
	if err != nil {
		return State{}, err
	}
	id, err := validateExistingFilePath(abs, nil)
	if err != nil {
		return State{}, err
	}
	db, _, err := openSnapshotReader(abs, dir, id)
	if err != nil {
		return State{}, err
	}
	acquireBookFDRef(id)
	defer releaseBookFDRef(id)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return State{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return State{}, err
	}
	defer tx.Rollback()
	s, head, err := replayFrom(tx, State{}, "", seal.AtMS-1)
	if err != nil || head != seal.SourceHead || !validMilestone(s, seal.ID, seal) || !seal.bindsProjection(s) {
		return State{}, ErrDenied
	}
	if err := tx.Commit(); err != nil {
		return State{}, err
	}
	markEventsReaderIdle(conn, abs)
	return s, nil
}

func (m Milestone) bindsProjection(s State) bool {
	pin := HeadReceipt{Format: projectionFormat, Seq: s.Seq, HeadSHA256: m.SourceHead, StateSHA256: m.CheckDigest("book.verify")}
	return verifyPrefix(&pin, s, m.SourceHead) == nil
}

// The SQLite writer lock is already held. Compare both the actual event
// hash and the projection commitment, not just a mutable callback sequence.
func (x *Tx) MatchesSnapshot(v VerifyResult) bool {
	return v.OK && v.Format == projectionFormat && x.prior.seq == v.Seq && x.prior.hash == v.HeadSHA256 && x.prior.checksum == v.StateSHA256
}
