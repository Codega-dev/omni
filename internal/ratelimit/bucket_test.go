package ratelimit

import (
	"testing"
	"time"
)

func TestBucket_RefillCapsAtCapacity(t *testing.T) {
	t0 := time.Unix(0, 0)
	b := newBucket(Config{Capacity: 100, RefillRate: 10}, t0)
	b.remaining = 50
	b.charge(0, t0.Add(100*time.Second)) // would credit 1000, must cap at 100
	if b.remaining != 100 {
		t.Errorf("remaining = %v, want it capped at 100", b.remaining)
	}
}

func TestBucket_AllowAndOverspend(t *testing.T) {
	t0 := time.Unix(0, 0)
	b := newBucket(Config{Capacity: 100, RefillRate: 0}, t0)
	if !b.allow(t0) {
		t.Fatal("a fresh bucket should allow")
	}
	b.charge(150, t0)
	if b.remaining >= 0 {
		t.Errorf("remaining = %v, want negative after overspend", b.remaining)
	}
	if b.allow(t0) {
		t.Error("a bucket in deficit should reject")
	}
}

func TestBucket_RefillRecoversFromDeficit(t *testing.T) {
	t0 := time.Unix(0, 0)
	b := newBucket(Config{Capacity: 100, RefillRate: 10}, t0)
	b.charge(150, t0) // remaining = -50
	if b.allow(t0) {
		t.Fatal("should reject while in deficit")
	}
	// 6s at 10 ms/s credits 60, clearing the -50 deficit to +10.
	if !b.allow(t0.Add(6 * time.Second)) {
		t.Error("should allow once refill has cleared the deficit")
	}
}

func TestBucket_Idle(t *testing.T) {
	t0 := time.Unix(0, 0)
	b := newBucket(Config{Capacity: 100}, t0)
	if b.idle(t0.Add(time.Minute), 5*time.Minute) {
		t.Error("a bucket touched within the window is not idle")
	}
	if !b.idle(t0.Add(10*time.Minute), 5*time.Minute) {
		t.Error("a bucket untouched past the window is idle")
	}
}
