package playbook

import (
	"fmt"
	"strings"

	"contextos/internal/extractor"
	"contextos/internal/store"
)

// DistillFromEvents turns session event histories into reusable strategy and pitfall delta operations.
func DistillFromEvents(events []store.EventRecord, revision, repoRoot string) []DeltaOp {
	if len(events) == 0 {
		return nil
	}
	pipe := extractor.NewPipeline(revision)
	var ops []DeltaOp
	seen := make(map[string]bool)

	for _, ev := range events {
		claims := pipe.ExtractFromText(ev.Payload, ev.EventType, ev.SessionID, repoRoot)
		for _, c := range claims {
			if c.Tainted {
				continue
			}
			sec := SectionStrategy
			switch strings.ToLower(c.Kind) {
			case "constraint":
				sec = SectionConstraint
			case "failure":
				sec = SectionPitfall
			case "decision":
				sec = SectionStrategy
			default:
				sec = SectionVerification
			}
			key := string(sec) + "|" + strings.ToLower(strings.TrimSpace(c.Claim))
			if seen[key] {
				continue
			}
			seen[key] = true

			ops = append(ops, DeltaOp{
				Action:      "add",
				Section:     sec,
				Content:     c.Claim,
				OriginEvent: ev.EventType,
				Authority:   c.Authority,
				Revision:    revision,
				Evidence:    []string{fmt.Sprintf("event:%d:%s", ev.ID, ev.EventType)},
			})
		}
	}

	// Spot recurring failure-then-success patterns as actionable verification tips.
	var lastFailureEvent string
	for _, ev := range events {
		lower := strings.ToLower(ev.EventType + " " + ev.Payload)
		if strings.Contains(lower, "fail") || strings.Contains(lower, "error") {
			lastFailureEvent = ev.EventType
		} else if lastFailureEvent != "" && (strings.Contains(lower, "pass") || strings.Contains(lower, "ok  ") || strings.Contains(lower, "success")) {
			tip := "Re-run verification tests after addressing " + lastFailureEvent + " failures before finishing"
			key := string(SectionVerification) + "|" + strings.ToLower(tip)
			if !seen[key] {
				seen[key] = true
				ops = append(ops, DeltaOp{
					Action:      "add",
					Section:     SectionVerification,
					Content:     tip,
					OriginEvent: "test",
					Authority:   "test",
					Revision:    revision,
					Evidence:    []string{fmt.Sprintf("recovery:%s->%s", lastFailureEvent, ev.EventType)},
				})
			}
			lastFailureEvent = ""
		}
	}
	return ops
}
