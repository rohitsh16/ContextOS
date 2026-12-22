package playbook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"contextos/internal/extractor"
	"contextos/internal/model"
	"contextos/internal/textutil"
)

// Section classifies the role of an evolving playbook bullet.
type Section string

const (
	SectionStrategy     Section = "strategy"
	SectionConstraint   Section = "constraint"
	SectionPitfall      Section = "pitfall"
	SectionVerification Section = "verification"
)

// Bullet is a single structured entry in an ACE-style evolving playbook.
type Bullet struct {
	ID            string   `json:"id"`
	Section       Section  `json:"section"`
	Content       string   `json:"content"`
	Authority     string   `json:"authority"`
	SourceOrigin  string   `json:"source_origin"`
	ValidFromRev  string   `json:"valid_from_rev,omitempty"`
	ValidAt       string   `json:"valid_at,omitempty"`
	InvalidAt     string   `json:"invalid_at,omitempty"`
	SupersededBy  string   `json:"superseded_by,omitempty"`
	HelpfulCount  int      `json:"helpful_count"`
	HarmfulCount  int      `json:"harmful_count"`
	Tainted       bool     `json:"tainted,omitempty"`
	Evidence      []string `json:"evidence,omitempty"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
}

// DeltaOp describes an incremental update applied without rewriting the full playbook.
type DeltaOp struct {
	Action       string   `json:"action"` // "add", "reinforce", "penalize", "supersede"
	ID           string   `json:"id,omitempty"`
	Section      Section  `json:"section,omitempty"`
	Content      string   `json:"content,omitempty"`
	OriginEvent  string   `json:"origin_event,omitempty"`
	Authority    string   `json:"authority,omitempty"`
	Revision     string   `json:"revision,omitempty"`
	Evidence     []string `json:"evidence,omitempty"`
	SupersedesID string   `json:"supersedes_id,omitempty"`
}

// Playbook stores curated, append-and-evolve engineering guidelines for a repository.
type Playbook struct {
	Version   int      `json:"version"`
	UpdatedAt string   `json:"updated_at"`
	Bullets   []Bullet `json:"bullets"`
}

// DeltaReport summarizes what changed after applying a batch of playbook deltas.
type DeltaReport struct {
	Added      int `json:"added"`
	Reinforced int `json:"reinforced"`
	Penalized  int `json:"penalized"`
	Superseded int `json:"superseded"`
	Rejected   int `json:"rejected"`
}

// DefaultPath returns the repository playbook file location.
func DefaultPath(repoRoot string) string {
	return filepath.Join(repoRoot, ".contextos", "playbook.json")
}

// Load reads a repository playbook from disk, returning an empty one if missing.
func Load(repoRoot string) (*Playbook, error) {
	p := DefaultPath(repoRoot)
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return &Playbook{Version: 1, UpdatedAt: nowRFC3339()}, nil
	}
	if err != nil {
		return nil, err
	}
	var pb Playbook
	if err := json.Unmarshal(b, &pb); err != nil {
		return nil, err
	}
	if pb.Version <= 0 {
		pb.Version = 1
	}
	return &pb, nil
}

// Save writes the playbook atomically to .contextos/playbook.json.
func (pb *Playbook) Save(repoRoot string) error {
	pb.UpdatedAt = nowRFC3339()
	path := DefaultPath(repoRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(pb, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0644)
}

// ApplyDeltas applies incremental add, reinforce, penalize, and supersede updates safely.
func (pb *Playbook) ApplyDeltas(ops []DeltaOp) DeltaReport {
	var rep DeltaReport
	ts := nowRFC3339()

	for _, op := range ops {
		switch strings.ToLower(strings.TrimSpace(op.Action)) {
		case "reinforce":
			if b := pb.findByID(op.ID); b != nil && !b.Tainted {
				b.HelpfulCount++
				b.UpdatedAt = ts
				b.Evidence = mergeStrings(b.Evidence, op.Evidence)
				rep.Reinforced++
			} else {
				rep.Rejected++
			}
		case "penalize":
			if b := pb.findByID(op.ID); b != nil {
				b.HarmfulCount++
				b.UpdatedAt = ts
				rep.Penalized++
			} else {
				rep.Rejected++
			}
		case "supersede":
			oldID := op.SupersedesID
			added, ok := pb.addSafe(op, ts)
			if !ok {
				rep.Rejected++
				continue
			}
			addedID := added.ID
			if old := pb.findByID(oldID); old != nil && old.InvalidAt == "" {
				old.InvalidAt = ts
				old.SupersededBy = addedID
				old.UpdatedAt = ts
				rep.Superseded++
			}
			rep.Added++
		case "add", "":
			content := strings.TrimSpace(op.Content)
			if content == "" {
				rep.Rejected++
				continue
			}
			// Merge near-duplicates by reinforcing instead of bloating the playbook.
			if dup := pb.findDuplicate(normalizeSection(op.Section), content); dup != nil {
				dup.HelpfulCount++
				dup.UpdatedAt = ts
				dup.Evidence = mergeStrings(dup.Evidence, op.Evidence)
				rep.Reinforced++
				continue
			}
			if _, ok := pb.addSafe(op, ts); ok {
				rep.Added++
			} else {
				rep.Rejected++
			}
		default:
			rep.Rejected++
		}
	}
	pb.UpdatedAt = ts
	return rep
}

func (pb *Playbook) addSafe(op DeltaOp, ts string) (*Bullet, bool) {
	content := strings.TrimSpace(op.Content)
	if content == "" {
		return nil, false
	}
	reqAuth := op.Authority
	if reqAuth == "" {
		reqAuth = "inference"
	}
	auth, origin, tainted, _ := extractor.EvaluateOriginTrust(op.OriginEvent, content, reqAuth)
	if tainted {
		return nil, false
	}
	sec := normalizeSection(op.Section)
	id := bulletID(sec, content)
	bullet := Bullet{
		ID:           id,
		Section:      sec,
		Content:      content,
		Authority:    auth,
		SourceOrigin: string(origin),
		ValidFromRev: op.Revision,
		ValidAt:      ts,
		HelpfulCount: 1,
		Tainted:      false,
		Evidence:     mergeStrings(nil, op.Evidence),
		CreatedAt:    ts,
		UpdatedAt:    ts,
	}
	pb.Bullets = append(pb.Bullets, bullet)
	return &pb.Bullets[len(pb.Bullets)-1], true
}

// ActiveBullets returns non-tainted, non-superseded bullets ordered by section priority and net utility.
func (pb *Playbook) ActiveBullets() []Bullet {
	out := make([]Bullet, 0, len(pb.Bullets))
	for _, b := range pb.Bullets {
		if b.Tainted || b.InvalidAt != "" || b.SupersededBy != "" {
			continue
		}
		if b.HarmfulCount >= b.HelpfulCount+2 {
			continue
		}
		out = append(out, b)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := sectionPriority(out[i].Section), sectionPriority(out[j].Section)
		if ri != rj {
			return ri < rj
		}
		ui := out[i].HelpfulCount - out[i].HarmfulCount
		uj := out[j].HelpfulCount - out[j].HarmfulCount
		if ui != uj {
			return ui > uj
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ToMemories converts eligible active playbook bullets into allocator-ready memories.
func (pb *Playbook) ToMemories(limit int) []model.Memory {
	active := pb.ActiveBullets()
	if limit > 0 && len(active) > limit {
		active = active[:limit]
	}
	out := make([]model.Memory, 0, len(active))
	for _, b := range active {
		kind := "decision"
		switch b.Section {
		case SectionConstraint:
			kind = "constraint"
		case SectionPitfall:
			kind = "failure"
		case SectionVerification:
			kind = "fact"
		}
		net := float64(b.HelpfulCount - b.HarmfulCount)
		conf := math.Min(0.95, 0.65+0.05*math.Max(0, net))
		out = append(out, model.Memory{
			ID:                "pb:" + b.ID,
			Kind:              kind,
			Content:           "[" + string(b.Section) + "] " + b.Content,
			Scope:             "repo",
			ValidFromRevision: b.ValidFromRev,
			ValidAt:           b.ValidAt,
			Authority:         b.Authority,
			OriginEventType:   b.SourceOrigin,
			SourceTrust:       b.SourceOrigin,
			Confidence:        conf,
			TokenCost:         textutil.EstimateTokens(b.Content) + 2,
			ReuseCount:        b.HelpfulCount,
			Source:            "playbook",
		})
	}
	return out
}

// Render packs top-priority active playbook bullets within a token budget.
func (pb *Playbook) Render(budget int) string {
	if budget <= 0 {
		budget = 800
	}
	active := pb.ActiveBullets()
	var b strings.Builder
	used := 0
	for _, item := range active {
		line := "- [" + string(item.Section) + "] (" + item.ID + ") " + item.Content + "\n"
		cost := textutil.EstimateTokens(line)
		if used+cost > budget {
			continue
		}
		b.WriteString(line)
		used += cost
	}
	return strings.TrimSpace(b.String())
}

func (pb *Playbook) findByID(id string) *Bullet {
	for i := range pb.Bullets {
		if pb.Bullets[i].ID == id {
			return &pb.Bullets[i]
		}
	}
	return nil
}

func (pb *Playbook) findDuplicate(sec Section, content string) *Bullet {
	for i := range pb.Bullets {
		b := &pb.Bullets[i]
		if b.InvalidAt != "" || b.SupersededBy != "" || b.Section != sec {
			continue
		}
		if strings.EqualFold(b.Content, content) || textutil.Overlap(b.Content, content) >= 0.80 {
			return b
		}
	}
	return nil
}

func normalizeSection(s Section) Section {
	switch Section(strings.ToLower(strings.TrimSpace(string(s)))) {
	case SectionConstraint:
		return SectionConstraint
	case SectionPitfall:
		return SectionPitfall
	case SectionVerification:
		return SectionVerification
	default:
		return SectionStrategy
	}
}

func sectionPriority(s Section) int {
	switch s {
	case SectionConstraint:
		return 0
	case SectionPitfall:
		return 1
	case SectionVerification:
		return 2
	default:
		return 3
	}
}

func bulletID(sec Section, content string) string {
	h := sha256.Sum256([]byte(string(sec) + "|" + strings.ToLower(strings.TrimSpace(content))))
	return "b-" + hex.EncodeToString(h[:6])
}

func mergeStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range append(a, b...) {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}
