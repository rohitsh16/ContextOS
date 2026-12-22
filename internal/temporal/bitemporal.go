package temporal

import (
	"time"

	"contextos/internal/model"
)

// EnsureBiTemporalDefaults fills missing valid-time and system-time timestamps on a memory.
func EnsureBiTemporalDefaults(m *model.Memory, now time.Time) {
	if m == nil {
		return
	}
	ts := now.UTC().Format(time.RFC3339Nano)
	if m.CreatedAt == "" {
		if m.Timestamp != "" {
			m.CreatedAt = m.Timestamp
		} else {
			m.CreatedAt = ts
		}
	}
	if m.ValidAt == "" {
		m.ValidAt = m.CreatedAt
	}
}

// CloseValidityWindow marks a memory invalid and expired without erasing its historical record.
func CloseValidityWindow(m *model.Memory, at time.Time, rev, supersededBy string) {
	if m == nil {
		return
	}
	ts := at.UTC().Format(time.RFC3339Nano)
	if m.InvalidAt == "" {
		m.InvalidAt = ts
	}
	if m.ExpiredAt == "" {
		m.ExpiredAt = ts
	}
	if rev != "" && m.InvalidatedAtRevision == "" {
		m.InvalidatedAtRevision = rev
	}
	if supersededBy != "" && m.SupersededBy == "" {
		m.SupersededBy = supersededBy
	}
}

// IsValidAsOf reports whether a memory was valid in the real world at validAt
// and known as active by the store at systemAt.
func IsValidAsOf(m model.Memory, validAt, systemAt time.Time) bool {
	if !systemAt.IsZero() {
		if created, ok := parseTimestamp(m.CreatedAt); ok && created.After(systemAt) {
			return false
		}
		if expired, ok := parseTimestamp(m.ExpiredAt); ok && !expired.After(systemAt) {
			return false
		}
	}
	if !validAt.IsZero() {
		if vFrom, ok := parseTimestamp(m.ValidAt); ok && vFrom.After(validAt) {
			return false
		}
		if vEnd, ok := parseTimestamp(m.InvalidAt); ok && !vEnd.After(validAt) {
			return false
		}
	}
	return true
}

// FilterAsOf returns memories that were valid at validAt and active in the store at systemAt.
func FilterAsOf(memories []model.Memory, validAt, systemAt time.Time) []model.Memory {
	out := make([]model.Memory, 0, len(memories))
	for _, m := range memories {
		if IsValidAsOf(m, validAt, systemAt) {
			out = append(out, m)
		}
	}
	return out
}

func parseTimestamp(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}
