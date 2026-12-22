package controller

import (
	"testing"
	"time"
)

func resetPQCSignalRates() {
	pqcSignalRateMu.Lock()
	pqcSignalRates = map[string][]time.Time{}
	pqcSignalRateMu.Unlock()
}

func TestAllowPQCSignalDeletesExpiredKeys(t *testing.T) {
	resetPQCSignalRates()
	t.Cleanup(resetPQCSignalRates)

	key := "from->to"
	pqcSignalRateMu.Lock()
	pqcSignalRates[key] = []time.Time{time.Now().Add(-2 * time.Minute)}
	pqcSignalRateMu.Unlock()

	if !allowPQCSignal("from", "to") {
		t.Fatal("expected expired window to allow a new signal")
	}

	pqcSignalRateMu.Lock()
	defer pqcSignalRateMu.Unlock()
	times, ok := pqcSignalRates[key]
	if !ok {
		t.Fatal("expected allowed request to re-insert the key")
	}
	if len(times) != 1 {
		t.Fatalf("expected one timestamp after re-insert, got %d", len(times))
	}
}

func TestAllowPQCSignalEvictsStaleMapEntries(t *testing.T) {
	resetPQCSignalRates()
	t.Cleanup(resetPQCSignalRates)

	pqcSignalRateMu.Lock()
	pqcSignalRates["stale->peer"] = []time.Time{time.Now().Add(-2 * time.Minute)}
	pqcSignalRateMu.Unlock()

	if !allowPQCSignal("from", "to") {
		t.Fatal("expected first signal to be allowed")
	}

	pqcSignalRateMu.Lock()
	defer pqcSignalRateMu.Unlock()
	if _, ok := pqcSignalRates["stale->peer"]; ok {
		t.Fatal("expected stale key to be evicted")
	}
	if _, ok := pqcSignalRates["from->to"]; !ok {
		t.Fatal("expected current key to remain")
	}
}

func TestAllowPQCSignalEnforcesLimit(t *testing.T) {
	resetPQCSignalRates()
	t.Cleanup(resetPQCSignalRates)

	for i := 0; i < pqcSignalRateLimitMax; i++ {
		if !allowPQCSignal("from", "to") {
			t.Fatalf("request %d should be allowed", i+1)
		}
	}
	if allowPQCSignal("from", "to") {
		t.Fatal("expected rate limit to deny the next request")
	}
}
