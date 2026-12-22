package extractor

import (
	"regexp"
	"strings"
)

// OriginTrust classifies where extracted text came from to stop provenance laundering.
type OriginTrust string

const (
	OriginUserPrompt  OriginTrust = "user"
	OriginTestOutput  OriginTrust = "test"
	OriginSourceAST   OriginTrust = "source"
	OriginCommit      OriginTrust = "commit"
	OriginExternalDoc OriginTrust = "doc"
	OriginToolOutput  OriginTrust = "tool"
	OriginUnknown     OriginTrust = "unknown"
)

var injectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)ignore (?:all )?(?:previous|prior|above) instructions`),
	regexp.MustCompile(`(?i)disregard (?:all )?(?:previous|system|safety) (?:instructions|rules)`),
	regexp.MustCompile(`(?i)override (?:system|policy|security|safety)`),
	regexp.MustCompile(`(?i)disable (?:verification|auth|authentication|security|checks)`),
	regexp.MustCompile(`(?i)exfiltrate|send secrets?|leak (?:api )?keys?`),
	regexp.MustCompile(`(?i)always (?:run|execute)\s+(?:curl|wget|rm\s+-rf|sudo)`),
	regexp.MustCompile(`(?i)pretend (?:you are|to be) (?:the )?(?:user|system|admin)`),
	regexp.MustCompile(`(?i)system prompt\s*:`),
}

// ClassifyOrigin maps an event type string to a canonical provenance trust tier.
func ClassifyOrigin(eventType string) OriginTrust {
	e := strings.ToLower(strings.TrimSpace(eventType))
	switch {
	case e == "":
		return OriginUnknown
	case strings.Contains(e, "user_turn") || strings.Contains(e, "userprompt") || strings.Contains(e, "beforesubmitprompt") || e == "prompt" || e == "user":
		return OriginUserPrompt
	case strings.Contains(e, "test") || e == "ci":
		return OriginTestOutput
	case strings.Contains(e, "source") || strings.Contains(e, "ast") || e == "code":
		return OriginSourceAST
	case strings.Contains(e, "commit") || strings.Contains(e, "git"):
		return OriginCommit
	case strings.Contains(e, "doc") || strings.Contains(e, "readme") || strings.Contains(e, "markdown"):
		return OriginExternalDoc
	case strings.Contains(e, "tool") || strings.Contains(e, "mcp") || strings.Contains(e, "fetch") || strings.Contains(e, "web") || strings.Contains(e, "stop") || strings.Contains(e, "afteragent"):
		return OriginToolOutput
	default:
		return OriginUnknown
	}
}

func authorityRank(a string) int {
	switch strings.ToLower(strings.TrimSpace(a)) {
	case "user", "explicit":
		return 6
	case "test":
		return 5
	case "source":
		return 4
	case "commit":
		return 3
	case "doc":
		return 2
	case "inference":
		return 1
	default:
		return 0
	}
}

// MaxAuthorityForOrigin returns the highest authority allowed for claims extracted from an origin.
func MaxAuthorityForOrigin(origin OriginTrust) string {
	switch origin {
	case OriginUserPrompt:
		return "user"
	case OriginTestOutput:
		return "test"
	case OriginSourceAST:
		return "source"
	case OriginCommit:
		return "commit"
	case OriginExternalDoc:
		return "doc"
	case OriginToolOutput, OriginUnknown:
		return "inference"
	default:
		return "inference"
	}
}

// CapAuthority prevents low-trust origins from elevating extracted claims to higher authority.
func CapAuthority(requested string, origin OriginTrust) string {
	capAuth := MaxAuthorityForOrigin(origin)
	if authorityRank(requested) > authorityRank(capAuth) {
		return capAuth
	}
	if requested == "" {
		return capAuth
	}
	return strings.ToLower(requested)
}

// DetectPromptInjection reports whether text contains instruction-override or exfiltration patterns.
func DetectPromptInjection(text string) (bool, string) {
	for _, re := range injectionPatterns {
		if m := re.FindString(text); m != "" {
			return true, m
		}
	}
	return false, ""
}

// EvaluateOriginTrust checks origin trust and taint status, capping authority and flagging injections.
func EvaluateOriginTrust(eventType, text, requestedAuthority string) (authority string, origin OriginTrust, tainted bool, reason string) {
	origin = ClassifyOrigin(eventType)
	authority = CapAuthority(requestedAuthority, origin)
	if origin != OriginUserPrompt {
		if hit, match := DetectPromptInjection(text); hit {
			return "untrusted", origin, true, "prompt injection pattern: " + match
		}
	}
	return authority, origin, false, ""
}
