package app

import (
	"strconv"
	"testing"
	"time"
)

func TestAppleChallengeLimitsResetTogether(t *testing.T) {
	var limiter challengeLimiter
	start := time.Unix(0, 0)
	for ip := range 12 {
		for range 10 {
			if !limiter.allow(strconv.Itoa(ip), start) {
				t.Fatal("rejected challenge below per-IP and global limits")
			}
		}
		if limiter.allow(strconv.Itoa(ip), start.Add(59*time.Second)) {
			t.Fatal("per-IP limit exceeded")
		}
	}
	if limiter.allow("new", start) {
		t.Fatal("global limit exceeded")
	}
	if !limiter.allow("0", start.Add(time.Minute)) || len(limiter.ips) != 1 {
		t.Fatal("expired counts survived minute boundary")
	}
}
