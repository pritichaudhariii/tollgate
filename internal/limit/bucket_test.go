package limit

import (
	"testing"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
)

func TestBucket(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	b := NewBucket(c, 60, time.Minute) // one unit per second, burst of 60

	if ok, _ := b.Take(60); !ok {
		t.Fatal("a full bucket should allow a burst up to its capacity")
	}
	ok, wait := b.Take(10)
	if ok || wait != 10*time.Second {
		t.Fatalf("empty bucket: ok=%v wait=%v, want false and 10s", ok, wait)
	}
	c.Advance(10 * time.Second)
	if ok, _ := b.Take(10); !ok {
		t.Fatal("ten seconds should refill ten units")
	}
	c.Advance(time.Hour)
	if got := b.Level(); got != 60 {
		t.Fatalf("level after a long idle = %v, want the capacity 60", got)
	}
}

func TestBucketRefusesWhatCanNeverFit(t *testing.T) {
	b := NewBucket(clock.NewFake(time.Unix(0, 0)), 100, time.Minute)
	ok, wait := b.Take(101)
	if ok || wait != 0 || !b.TooLarge(101) || b.TooLarge(100) {
		t.Fatalf("ok=%v wait=%v: a request larger than the bucket is refused with no wait", ok, wait)
	}
}

func TestBucketAdjustCanGoIntoDebt(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	b := NewBucket(c, 100, 100*time.Second)
	b.Take(100)
	b.Adjust(-50) // the request turned out 50 larger than estimated
	if ok, wait := b.Take(1); ok || wait != 51*time.Second {
		t.Fatalf("in debt: ok=%v wait=%v, want false and 51s", ok, wait)
	}
	b.Adjust(500) // a refund never raises the level above capacity
	if got := b.Level(); got != 100 {
		t.Fatalf("level = %v, want 100", got)
	}
}

func TestNilBucketIsUnlimited(t *testing.T) {
	var b *Bucket = NewBucket(clock.Real{}, 0, time.Minute)
	if ok, _ := b.Take(1 << 40); !ok || b.TooLarge(1<<40) || b.Level() != 0 {
		t.Fatal("a zero limit means no limit")
	}
	b.Adjust(-5)
}
