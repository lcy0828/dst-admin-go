package httpapi

import (
	"strconv"
	"testing"
	"time"
)

func TestCompanionCheckCacheExpiryEvictionAndRemoval(t *testing.T) {
	h := &PlayerSelfHandler{}
	s := &h.checks
	start := time.Now().UTC()
	for i := 0; i <= maxCheckRooms; i++ {
		s.put(strconv.Itoa(i), checkObservation{keyID: "demo", ReceivedAt: start.Add(time.Duration(i) * time.Second)})
	}
	now := start.Add(time.Hour)
	if len(s.rooms) != maxCheckRooms || s.latest("0", now).keyID != "" || s.latest("1", now).keyID != "demo" {
		t.Fatal("cache not bounded by oldest observation")
	}
	h.ForgetCheck("1")
	if s.latest("1", now).keyID != "" || s.latest("2", start.Add(24*time.Hour+2*time.Second)).keyID != "" || s.latest("3", start).keyID != "" || s.latest("3", now).keyID != "demo" {
		t.Fatal("stale or future observation returned")
	}
}
