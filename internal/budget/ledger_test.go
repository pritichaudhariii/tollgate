package budget

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
)

func start() time.Time { return time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC) }

func TestReserveCommitRelease(t *testing.T) {
	l := New(clock.NewFake(start()), false)
	l.AddTeam("a", 100, "day")
	if !l.Reserve("a", 60) || l.Reserve("a", 60) {
		t.Fatal("the second reservation would exceed the cap")
	}
	l.Commit(60, Record{Team: "a", CostNano: 25, PromptTokens: 7, CompletionTokens: 3})
	u := l.Snapshot()[0]
	if u.SpentNano != 25 || u.ReservedNano != 0 || u.Requests != 1 || u.PromptTokens != 7 {
		t.Fatalf("after commit: %+v", u)
	}
	if !l.Reserve("a", 75) {
		t.Fatal("the unused part of a reservation is available again")
	}
	l.Release("a", 75)
	l.Commit(0, Record{Team: "a", SavedNano: 40, Cache: "hit"})
	u = l.Snapshot()[0]
	if u.ReservedNano != 0 || u.CacheHits != 1 || u.SavedNano != 40 || u.SpentNano != 25 {
		t.Fatalf("after release and a cache hit: %+v", u)
	}
}

func TestNoCapMeansNoLimit(t *testing.T) {
	l := New(clock.NewFake(start()), false)
	l.AddTeam("a", 0, "")
	if !l.Reserve("a", 1<<60) || l.Snapshot()[0].Period != "all" {
		t.Fatal("a team with no cap is never refused")
	}
}

// Two hundred requests arrive at once, each costing 1, against a cap of 50.
func admitted(naive bool) (admittedCount, spent int64) {
	l := New(clock.NewFake(start()), naive)
	l.AddTeam("a", 50, "day")
	var ok atomic.Int64
	var arrived, finished sync.WaitGroup
	gate := make(chan struct{})
	for i := 0; i < 200; i++ {
		arrived.Add(1)
		finished.Add(1)
		go func() {
			defer finished.Done()
			allowed := l.Reserve("a", 1)
			arrived.Done()
			<-gate // every request is in flight before any of them finishes
			if allowed {
				ok.Add(1)
				l.Commit(1, Record{Team: "a", CostNano: 1})
			}
		}()
	}
	arrived.Wait()
	close(gate)
	finished.Wait()
	return ok.Load(), l.Snapshot()[0].SpentNano
}

func TestReservationNeverOvershootsUnderConcurrency(t *testing.T) {
	if n, spent := admitted(false); n != 50 || spent != 50 {
		t.Fatalf("with reservation: admitted %d, spent %d, want exactly 50", n, spent)
	}
	if n, spent := admitted(true); n != 200 || spent != 200 {
		t.Fatalf("check-then-spend: admitted %d, spent %d; it should let all 200 through", n, spent)
	}
}

func TestBudgetResetsWithThePeriod(t *testing.T) {
	c := clock.NewFake(start())
	l := New(c, false)
	l.AddTeam("a", 10, "day")
	l.AddTeam("b", 10, "month")
	for _, team := range []string{"a", "b"} {
		l.Reserve(team, 10)
		l.Commit(10, Record{Team: team, CostNano: 10})
	}
	c.Advance(24 * time.Hour)
	if !l.Reserve("a", 10) || l.Reserve("b", 10) {
		t.Fatal("a daily budget resets at midnight UTC; a monthly one does not")
	}
	if got := l.Snapshot(); got[0].Period != "2026-03-11" || got[1].Period != "2026-03" {
		t.Fatalf("periods: %s %s", got[0].Period, got[1].Period)
	}
}

func TestLedgerSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	c := clock.NewFake(start())
	open := func() *Ledger {
		l := New(c, false)
		l.AddTeam("a", 100, "day")
		if err := l.Attach(path); err != nil {
			t.Fatal(err)
		}
		return l
	}
	first := open()
	first.Reserve("a", 30)
	first.Commit(30, Record{Time: c.Now(), Team: "a", CostNano: 30})
	first.Commit(0, Record{Time: c.Now().Add(-48 * time.Hour), Team: "a", CostNano: 999}) // an older day
	first.Commit(0, Record{Time: c.Now(), Team: "gone", CostNano: 5})                     // not this team's
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second := open()
	defer second.Close()
	if u := second.Snapshot()[0]; u.SpentNano != 30 || u.Requests != 1 {
		t.Fatalf("after restart: %+v, want today's 30 and nothing else", u)
	}
	if second.Reserve("a", 71) || !second.Reserve("a", 70) {
		t.Fatal("the cap applies to what was spent before the restart")
	}
	if err := New(c, false).Attach(filepath.Join(path, "nope")); err == nil {
		t.Fatal("an unusable path is an error")
	}
}
