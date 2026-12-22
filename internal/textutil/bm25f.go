package textutil

import (
	"math"
	"strings"
	"unicode"
)

// FieldedDoc breaks a code symbol or memory record into weighted retrieval fields.
type FieldedDoc struct {
	Name      string
	Signature string
	Path      string
	Body      string
}

// FieldWeights sets relative BM25F importance per field.
type FieldWeights struct {
	Name      float64
	Signature float64
	Path      float64
	Body      float64
}

// DefaultCodeFieldWeights prioritizes symbol names and signatures over body text.
func DefaultCodeFieldWeights() FieldWeights {
	return FieldWeights{
		Name:      3.0,
		Signature: 2.0,
		Path:      1.5,
		Body:      1.0,
	}
}

// SplitIdentifier breaks camelCase, PascalCase, snake_case, and acronym tokens into lowercase parts.
func SplitIdentifier(s string) []string {
	if s == "" {
		return nil
	}
	runes := []rune(s)
	var parts []string
	var cur []rune

	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}

	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 {
			prev := runes[i-1]
			var next rune
			if i+1 < len(runes) {
				next = runes[i+1]
			}
			// Split on lower->upper (getRepo) or acronym boundary (HTTPServer -> HTTP, Server).
			if unicode.IsLower(prev) && unicode.IsUpper(r) {
				flush()
			} else if unicode.IsUpper(prev) && unicode.IsUpper(r) && unicode.IsLower(next) {
				flush()
			} else if unicode.IsDigit(prev) != unicode.IsDigit(r) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return parts
}

// CodeTokens returns deduplicated identifier tokens plus their split camelCase/snake_case parts.
func CodeTokens(s string) []string {
	raw := strings.Fields(nonWord.ReplaceAllString(s, " "))
	out := make([]string, 0, len(raw)*2)
	seen := make(map[string]struct{}, len(raw)*2)

	add := func(tok string) {
		tok = strings.ToLower(tok)
		if len(tok) < 2 {
			return
		}
		if _, ok := seen[tok]; ok {
			return
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}

	for _, r := range raw {
		add(r)
		for _, part := range SplitIdentifier(r) {
			add(part)
		}
	}
	return out
}

func codeTokenCounts(s string) (map[string]int, int) {
	raw := strings.Fields(nonWord.ReplaceAllString(s, " "))
	counts := make(map[string]int, len(raw)*2)
	total := 0

	add := func(tok string) {
		tok = strings.ToLower(tok)
		if len(tok) < 2 {
			return
		}
		counts[tok]++
		total++
	}

	for _, r := range raw {
		lower := strings.ToLower(r)
		parts := SplitIdentifier(r)
		add(lower)
		// Avoid double-counting single-part identifiers.
		if len(parts) > 1 {
			for _, p := range parts {
				add(p)
			}
		}
	}
	return counts, total
}

// BM25FScore computes field-weighted BM25 relevance normalized to [0, 1] for code and memory lookup.
func BM25FScore(query string, doc FieldedDoc, weights FieldWeights) float64 {
	const k1, b = 1.5, 0.75
	qt := CodeTokens(query)
	if len(qt) == 0 {
		return 0
	}
	if weights.Name == 0 && weights.Signature == 0 && weights.Path == 0 && weights.Body == 0 {
		weights = DefaultCodeFieldWeights()
	}

	type fieldEntry struct {
		counts map[string]int
		length float64
		avgLen float64
		weight float64
	}

	fields := make([]fieldEntry, 0, 4)
	for _, f := range []struct {
		text   string
		avgLen float64
		weight float64
	}{
		{doc.Name, 3.0, weights.Name},
		{doc.Signature, 10.0, weights.Signature},
		{doc.Path, 5.0, weights.Path},
		{doc.Body, 25.0, weights.Body},
	} {
		if f.weight <= 0 || strings.TrimSpace(f.text) == "" {
			continue
		}
		cnt, l := codeTokenCounts(f.text)
		if l == 0 {
			continue
		}
		fields = append(fields, fieldEntry{
			counts: cnt,
			length: float64(l),
			avgLen: f.avgLen,
			weight: f.weight,
		})
	}
	if len(fields) == 0 {
		return 0
	}

	// Each term saturates over weighted pseudo-term-frequency across all fields.
	total := 0.0
	for _, term := range qt {
		tfWeighted := 0.0
		for _, f := range fields {
			tf := float64(f.counts[term])
			if tf <= 0 {
				continue
			}
			norm := 1.0 - b + b*(f.length/f.avgLen)
			tfWeighted += f.weight * (tf / norm)
		}
		if tfWeighted > 0 {
			total += tfWeighted / (k1 + tfWeighted)
		}
	}

	score := total / float64(len(qt))
	if score > 1 {
		return 1
	}
	return math.Max(0, score)
}
