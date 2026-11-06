package clock

import (
	"testing"
	"time"
)

func TestEnvironmentClock(t *testing.T) {
	t.Setenv("JAX_TEST_NOW", "2026-11-05T12:00:00-08:00")
	c := Environment{TestClock: true}
	got, err := c.Now()
	if err != nil || got.Format(time.RFC3339) != "2026-11-05T20:00:00Z" {
		t.Fatalf("Now = %v, %v", got, err)
	}
	t.Setenv("JAX_TEST_NOW", "2026-11-06T00:00:00Z")
	got, err = c.Now()
	if err != nil || got.Day() != 6 {
		t.Fatalf("clock did not advance: %v, %v", got, err)
	}
	t.Setenv("JAX_TEST_NOW", "bad")
	if _, err = c.Now(); err == nil {
		t.Fatal("accepted invalid test time")
	}
	c.TestClock = false
	before := time.Now()
	got, err = c.Now()
	if err != nil || got.Before(before) || got.After(time.Now()) {
		t.Fatalf("disabled test clock = %v, %v", got, err)
	}
	c.TestClock = true
	t.Setenv("JAX_TEST_NOW", "")
	got, err = c.Now()
	if err != nil || got.Before(before) {
		t.Fatalf("unset test clock = %v, %v", got, err)
	}
}
