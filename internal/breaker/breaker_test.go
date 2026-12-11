package breaker

import (
	"testing"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
)

func TestBreakerLifecycle(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	b := New(c, 3, 10*time.Second)

	for i := 0; i < 2; i++ {
		b.Allow()
		b.Failure()
	}
	b.Allow()
	b.Success() // a success in between resets the run
	for i := 0; i < 3; i++ {
		if !b.Allow() {
			t.Fatalf("failure %d: breaker opened early", i)
		}
		b.Failure()
	}
	if b.State() != Open || b.Allow() {
		t.Fatal("three consecutive failures should open the circuit")
	}

	c.Advance(10 * time.Second)
	if !b.Allow() || b.State() != HalfOpen {
		t.Fatal("after the cooldown one probe is allowed")
	}
	if b.Allow() {
		t.Fatal("only one probe at a time")
	}
	b.Failure()
	if b.State() != Open || b.Allow() {
		t.Fatal("a failed probe reopens the circuit for a full cooldown")
	}

	c.Advance(10 * time.Second)
	b.Allow()
	b.Success()
	if b.State() != Closed || !b.Allow() {
		t.Fatal("a successful probe closes the circuit")
	}
}

func TestAbandonedProbeDoesNotStrandTheBreaker(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	b := New(c, 1, time.Second)
	b.Allow()
	b.Failure()
	c.Advance(time.Second)
	b.Allow()   // the probe
	b.Abandon() // its caller hung up: no verdict on the provider
	if !b.Allow() {
		t.Fatal("the next request should get to probe")
	}
}

func TestNilBreakerNeverTrips(t *testing.T) {
	var b *Breaker = New(clock.Real{}, 0, time.Second)
	b.Failure()
	b.Success()
	b.Abandon()
	if !b.Allow() || b.State() != Closed || Open.String() != "open" {
		t.Fatal("a disabled breaker always allows")
	}
}
