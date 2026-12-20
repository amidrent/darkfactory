package runtime

import (
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/strict"
	"errors"
	"github.com/pelletier/go-toml/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

type Seat struct{ Provider, Family, Model string }

var pool = []Seat{
	{"codex", "openai", "gpt-6.3-astra"},
	{"agy", "google", "gemini-4-neon"},
	{"agy", "google", "gemini-4-hydrogen"},
	{"devin", "anthropic", "claude-opus-5.5"},
	{"devin", "devin", "swe-2.1"},
	{"opencode", "openai", "gpt-6.3-astra"},
	{"opencode", "google", "gemini-4-neon"},
	{"pi", "openai", "gpt-6.3-astra"},
	{"pi", "google", "gemini-4-neon"},
	{"pi", "google", "gemini-4-hydrogen"},
	{"pi", "anthropic", "claude-opus-5.5"},
	{"agy", "anthropic", "claude-opus-5.5"},
	{"pi", "deepseek", "deepseek-v4.1-flash-free"},
	{"pi", "deepseek", "deepseek-v4.1-flash"},
	{"pi", "deepseek", "deepseek-v4-pro"},
	{"agy", "google", "gemini-helium"},
	{"pi", "google", "gemini-helium"},
}

// MatchesRoleEntry reports whether s matches a role_providers entry specified
// either by provider name ("codex") or by exact seat key ("agy/gemini-4-neon").
func MatchesRoleEntry(s Seat, entry string) bool {
	return entry != "" && (s.Provider == entry || (s.Provider+"/"+s.Model) == entry)
}

// IsWritableRole reports whether a run may submit changes to its checkout.
func IsWritableRole(role string) bool {
	return role == "worker" || role == "simplify_apply"
}

func isSimplifyReview(role string) bool {
	return role == "simplify_finder" || role == "simplify_check"
}

// IsReviewRole identifies blind reviewers that can issue a verdict.
func IsReviewRole(role string) bool {
	return role == "critic" || role == "spec_critic" || role == "arbiter" || isSimplifyReview(role)
}

// Mirror the hardened seat filter for Simplify at the execution boundary,
// including batch tickets and drivers that did not pass through the router.
func (s Seat) eligibleFor(j Job) bool {
	if j.Profile == book.ProfileHardened && (isSimplifyReview(j.Role) || j.Role == "simplify_apply") &&
		(s.Provider == "pi" || s.Family == "deepseek") {
		return false
	}
	return s.Eligible(j.Role)
}

func (s Seat) Valid() bool { return slices.Contains(pool, s) }
func (s Seat) Eligible(role string) bool {
	if !s.Valid() {
		return false
	}
	switch role {
	case "check":
		return true
	case "critic", "spec_critic", "simplify_finder", "simplify_check":
		return s.Model != "gemini-4-hydrogen"
	case "arbiter":
		return s.Family != "deepseek" && s.Model != "gemini-4-hydrogen"
	case "spec_review":
		return s.Model != "gemini-4-hydrogen" && s.Model != "deepseek-v4.1-flash-free"
	case "worker", "simplify_apply":
		if s.Provider == "agy" && s.Family == "anthropic" && s.Model == "claude-opus-5.5" {
			return true
		}
		return s.Family != "anthropic" && s.Model != "gemini-4-hydrogen"
	case "teamlead":
		return s.Family != "anthropic" && s.Family != "deepseek" && s.Model != "gemini-4-hydrogen"
	}
	return false
}
func Route(seats []Seat, quota map[string]int, except ...string) (Seat, error) {
	for _, s := range seats {
		left, known := quota[s.Provider+"/"+s.Model]
		if s.Valid() && !slices.Contains(except, s.Family) && known && left >= 5 && left <= 100 {
			return s, nil
		}
	}
	return Seat{}, book.ErrDenied
}
func Effort(stack, exception, field string) (string, error) {
	return PlanEffort(Step{Stack: stack, Exception: exception, Field: field})
}
func PlanEffort(step Step) (string, error) {
	stack, exception, field := strings.ToLower(strings.TrimSpace(step.Stack)), step.Exception, step.Field
	if !book.Clean(stack) || len(stack) > 120 || !ModelsAllowed(stack) {
		return "", book.ErrDenied
	}
	if step.NewService && !slices.Contains([]string{"go", "rust", "react19"}, stack) {
		if stack != "python" || !strings.HasPrefix(exception, "ML_DSP_EXCEPTION:") || !slices.Contains([]string{"NumPy", "SciPy", "PyTorch", "SymPy", "Telethon", "existing ML core"}, strings.TrimSpace(strings.TrimPrefix(exception, "ML_DSP_EXCEPTION:"))) {
			return "", book.ErrDenied
		}
	}
	e := map[string]string{"brownfield": "medium", "bluefield": "high", "greenfield": "persistent"}[field]
	if e == "" {
		return "", book.ErrDenied
	}
	return e, nil
}

var ErrSpaceAbsent = errors.New("missing Herdr space")

var spaceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// ValidSpaceID reports whether space is a non-empty, safe Herdr Space ID.
func ValidSpaceID(space string) bool {
	return spaceIDPattern.MatchString(space)
}

type registeredSpace struct {
	ID, Name, Folder string
	Repo             string `json:"repo_id"`
}
type Registry struct{ spaces []registeredSpace }

// Use one registry snapshot for a whole inventory. A missing enrollment is
// distinct from a conflicting identity. Neither authorizes a terminal.
func ReadRegistry(path string) (Registry, error) {
	var doc struct {
		App struct {
			Value struct{ Spaces []registeredSpace }
		} `json:"herdr-app"`
	}
	b, err := os.ReadFile(path)
	if err != nil || strict.Decode(b, &doc) != nil || doc.App.Value.Spaces == nil {
		return Registry{}, fault.New("HERDR_REGISTRY", "Check --registry and the Herdr space list")
	}
	return Registry{doc.App.Value.Spaces}, nil
}

func Space(path, repo, id, name, pin string) (string, error) {
	r, err := ReadRegistry(path)
	if err != nil {
		return "", err
	}
	return r.Resolve(repo, id, name, pin)
}

func (r Registry) Resolve(repo, id, name, pin string) (string, error) {
	abs, e := filepath.EvalSymlinks(repo)
	if e != nil || !filepath.IsAbs(abs) || !filepath.IsAbs(repo) || name == "" || id == "" {
		return "", book.ErrDenied
	}
	found := ""
	for _, v := range r.spaces {
		dir, _ := filepath.EvalSymlinks(v.Folder)
		if dir != abs && v.Name != name && v.Repo != id && (pin == "" || pin != v.ID) {
			continue
		}
		if found != "" || dir != abs || v.Name != name || !ValidSpaceID(v.ID) || v.Repo != "" && v.Repo != id || pin != "" && pin != v.ID {
			return "", book.ErrDenied
		}
		found = v.ID
	}
	if found == "" {
		return "", ErrSpaceAbsent
	}
	count := 0
	for _, v := range r.spaces {
		if v.ID == found {
			count++
		}
	}
	if count != 1 {
		return "", book.ErrDenied
	}
	return found, nil
}

var trustLock sync.Mutex

func Trust(home, tree string) error {
	trustLock.Lock()
	defer trustLock.Unlock()
	dir := filepath.Join(home, ".codex")
	path := filepath.Join(dir, "config.toml")
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	real, e := filepath.EvalSymlinks(tree)
	info, statErr := os.Stat(tree)
	if statErr != nil || !info.IsDir() || e != nil || real != tree || !filepath.IsAbs(real) {
		return book.ErrDenied
	}
	if d, _ := filepath.EvalSymlinks(dir); d != dir {
		return book.ErrDenied
	}
	b, e := os.ReadFile(path)
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	if f, e := os.Lstat(path); e == nil && !f.Mode().IsRegular() {
		return book.ErrDenied
	}
	var root map[string]any
	if toml.Unmarshal(b, &root) != nil {
		return book.ErrDenied
	}
	if root == nil {
		root = map[string]any{}
	}
	sub := func(parent map[string]any, key string) map[string]any {
		if _, ok := parent[key]; !ok {
			parent[key] = map[string]any{}
		}
		m, _ := parent[key].(map[string]any)
		return m
	}
	p := sub(root, "projects")
	if p == nil {
		return book.ErrDenied
	}
	m := sub(p, tree)
	if m == nil {
		return book.ErrDenied
	}
	m["trust_level"] = "trusted"
	b, e = toml.Marshal(root)
	if e != nil {
		return e
	}
	return Atomic(path, b)
}
func Atomic(path string, b []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".df3-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	if err := f.Close(); e == nil {
		e = err
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}
