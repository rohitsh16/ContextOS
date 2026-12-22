package allocator

import (
	"sort"
	"strings"

	"contextos/internal/model"
	"contextos/internal/textutil"
)

// TriageTier classifies memories for type-aware compaction and retention policies.
type TriageTier int

const (
	TierInvariant TriageTier = iota // Constraints and decisions: keep verbatim, pin first.
	TierSafety                      // Failure postmortems: keep verbatim, high priority.
	TierReference                   // Code AST symbols and facts: compact to signatures + paths.
	TierEpisodic                    // States and observations: aggressively trim when tight.
)

// ClassifyTriageTier assigns a knowledge triage tier based on memory kind.
func ClassifyTriageTier(kind string) TriageTier {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "constraint", "decision":
		return TierInvariant
	case "failure":
		return TierSafety
	case "state", "observation":
		return TierEpisodic
	default:
		return TierReference
	}
}

// IsStableKind reports whether a candidate kind belongs in the KV-cacheable stable prefix.
func IsStableKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "decision", "constraint", "fact", "code",
		"file", "function", "func", "type", "method", "struct", "interface", "const", "var", "class":
		return true
	default:
		return false
	}
}

// stableKindRank provides deterministic ordering inside the stable prefix for cache stability.
func stableKindRank(kind string) int {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "constraint":
		return 0
	case "decision":
		return 1
	case "fact":
		return 2
	case "file":
		return 3
	case "type", "struct", "interface", "class":
		return 4
	default:
		return 5
	}
}

// TypeCompact applies type-specific compaction so invariants stay verbatim while bulky logs shrink.
func TypeCompact(m model.Memory, maxTokens int) model.Memory {
	if maxTokens <= 0 {
		return m
	}
	cur := m.TokenCost
	if cur <= 0 {
		cur = textutil.EstimateTokens(m.Content)
	}
	if cur <= maxTokens {
		return m
	}

	tier := ClassifyTriageTier(m.Kind)
	if tier == TierInvariant || tier == TierSafety {
		// Never paraphrase or truncate hard rules and failure guardrails.
		return m
	}

	out := m
	if tier == TierReference {
		// Keep the leading signature/header line when compacting code references.
		lines := strings.Split(strings.TrimSpace(m.Content), "\n")
		head := lines[0]
		if m.Location != "" && !strings.Contains(head, m.Location) {
			head = head + " (" + m.Location + ")"
		}
		if textutil.EstimateTokens(head) <= maxTokens {
			out.Content = head
			out.TokenCost = textutil.EstimateTokens(head)
			return out
		}
	}

	out.Content = trimToTokens(m.Content, maxTokens)
	out.TokenCost = textutil.EstimateTokens(out.Content)
	return out
}

// TypeDecompose splits oversized text into bounded chunks and copies in-scope rules onto each chunk.
func TypeDecompose(m model.Memory, chunkTokens int, inScopeRules []model.Memory) []model.Memory {
	if chunkTokens <= 0 {
		chunkTokens = 512
	}
	tok := m.TokenCost
	if tok <= 0 {
		tok = textutil.EstimateTokens(m.Content)
	}
	if tok <= chunkTokens {
		return []model.Memory{m}
	}

	ruleLines := make([]string, 0, len(inScopeRules))
	for _, r := range inScopeRules {
		if ClassifyTriageTier(r.Kind) == TierInvariant || ClassifyTriageTier(r.Kind) == TierSafety {
			ruleLines = append(ruleLines, "[rule] "+strings.TrimSpace(r.Content))
		}
	}
	rulePrefix := ""
	ruleCost := 0
	if len(ruleLines) > 0 {
		rulePrefix = strings.Join(ruleLines, "\n") + "\n"
		ruleCost = textutil.EstimateTokens(rulePrefix)
	}

	words := strings.Fields(m.Content)
	if len(words) == 0 {
		return []model.Memory{m}
	}
	wordsPerChunk := int(float64(max(16, chunkTokens-ruleCost)) / 1.3)
	if wordsPerChunk < 16 {
		wordsPerChunk = 16
	}

	var chunks []model.Memory
	for i := 0; i < len(words); i += wordsPerChunk {
		end := i + wordsPerChunk
		if end > len(words) {
			end = len(words)
		}
		body := rulePrefix + strings.Join(words[i:end], " ")
		cp := m
		cp.ID = m.ID + "#part" + string(rune('a'+len(chunks)%26))
		cp.Content = body
		cp.TokenCost = textutil.EstimateTokens(body)
		chunks = append(chunks, cp)
	}
	return chunks
}

// pinInvariantCandidates reserves a bounded budget slice for eligible constraints, decisions, and failures.
func pinInvariantCandidates(cands []model.Candidate, budget int, fraction float64) (selected []model.Candidate, used int) {
	if budget <= 0 || fraction <= 0 {
		return nil, 0
	}
	capTokens := int(float64(budget) * fraction)
	if capTokens <= 0 {
		return nil, 0
	}

	// Rank invariant/safety candidates by score without letting bulky blobs starve crisp rules.
	indices := make([]int, 0)
	for i := range cands {
		if strings.HasPrefix(cands[i].Reason, "rejected:") {
			continue
		}
		tier := ClassifyTriageTier(cands[i].Kind)
		if tier == TierInvariant || tier == TierSafety {
			indices = append(indices, i)
		}
	}
	sort.SliceStable(indices, func(a, b int) bool {
		ta := ClassifyTriageTier(cands[indices[a]].Kind)
		tb := ClassifyTriageTier(cands[indices[b]].Kind)
		if ta != tb {
			return ta < tb
		}
		return cands[indices[a]].Density > cands[indices[b]].Density
	})

	for _, idx := range indices {
		c := &cands[idx]
		if c.Tokens > capTokens-used {
			continue
		}
		c.Selected = true
		c.Reason = "selected: triage invariant pin"
		selected = append(selected, *c)
		used += c.Tokens
	}
	return selected, used
}

// orderVariableUShaped places supporting items in the middle and high-priority active state/failures at the end.
func orderVariableUShaped(items []model.Candidate) []model.Candidate {
	if len(items) <= 1 {
		return items
	}
	out := make([]model.Candidate, len(items))
	copy(out, items)
	// Ascending by score puts weaker/supporting items first (middle of prompt)
	// and highest-salience items last (recency tail near the user query).
	sort.SliceStable(out, func(i, j int) bool {
		ti := ClassifyTriageTier(out[i].Kind)
		tj := ClassifyTriageTier(out[j].Kind)
		if ti != tj {
			return ti > tj // Episodic first (middle), Safety/Failure last (tail).
		}
		return out[i].Score < out[j].Score
	})
	return out
}

func trimToTokens(s string, maxTokens int) string {
	words := strings.Fields(s)
	if len(words) == 0 {
		return s
	}
	limit := int(float64(maxTokens) / 1.3)
	if limit < 1 {
		limit = 1
	}
	if len(words) <= limit {
		return s
	}
	return strings.Join(words[:limit], " ") + " …"
}
