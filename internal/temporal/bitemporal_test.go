package temporal

import (
	"testing"
	"time"

	"contextos/internal/model"
)

func TestBiTemporalAsOfQueries(t *testing.T) {
	t0 := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

	oldMem := model.Memory{ID: "kafka", Kind: "decision", Content: "Use Kafka"}
	EnsureBiTemporalDefaults(&oldMem, t0)
	CloseValidityWindow(&oldMem, t1, "rev-2", "nats")

	newMem := model.Memory{ID: "nats", Kind: "decision", Content: "Use NATS"}
	EnsureBiTemporalDefaults(&newMem, t1)

	all := []model.Memory{oldMem, newMem}

	// Querying as of Jan 20 must return only Kafka.
	jan20 := t0.Add(10 * 24 * time.Hour)
	atJan := FilterAsOf(all, jan20, jan20)
	if len(atJan) != 1 || atJan[0].ID != "kafka" {
		t.Fatalf("expected only kafka at Jan 20, got %+v", atJan)
	}

	// Querying as of Mar 10 must return only NATS.
	atMar := FilterAsOf(all, t2, t2)
	if len(atMar) != 1 || atMar[0].ID != "nats" {
		t.Fatalf("expected only nats at Mar 10, got %+v", atMar)
	}

	// Historical belief check: asking on Mar 10 what was true on Jan 20.
	if IsValidAsOf(oldMem, jan20, t2) {
		t.Fatal("expired record must not look active at Mar 10 system time")
	}
	if !IsValidAsOf(oldMem, jan20, jan20) {
		t.Fatal("old record must be valid at Jan 20 on both axes")
	}
}
