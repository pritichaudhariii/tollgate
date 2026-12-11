// Package budget tracks what each team has spent and enforces its cap.
//
// Money is held as integer nano-dollars. One dollar per million tokens is
// exactly 1000 nano-dollars per token, so costs are integer arithmetic and a
// ledger of a million requests sums to the cent.
package budget

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
)

// NanoPerUSD converts between dollars and the ledger's unit.
const NanoPerUSD = 1_000_000_000

// Record is one finished request. Records are appended to the ledger file and
// replayed at startup, so a restart does not forget what was spent.
type Record struct {
	Time             time.Time `json:"time"`
	RequestID        string    `json:"request_id"`
	Team             string    `json:"team"`
	Model            string    `json:"model"`
	Provider         string    `json:"provider,omitempty"`
	PromptTokens     int64     `json:"prompt_tokens"`
	CompletionTokens int64     `json:"completion_tokens"`
	CostNano         int64     `json:"cost_nano"`
	SavedNano        int64     `json:"saved_nano,omitempty"`
	Cache            string    `json:"cache,omitempty"`
	Status           int       `json:"status"`
}

// Usage is a team's position in the current budget period.
type Usage struct {
	Team             string `json:"team"`
	Period           string `json:"period"`
	CapNano          int64  `json:"cap_nano"`
	SpentNano        int64  `json:"spent_nano"`
	ReservedNano     int64  `json:"reserved_nano"`
	SavedNano        int64  `json:"saved_nano"`
	Requests         int64  `json:"requests"`
	CacheHits        int64  `json:"cache_hits"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
}

type account struct {
	Usage
	window string
}

// Ledger enforces budgets by reservation.
//
// Checking the balance when a request arrives and adding its cost when it
// finishes leaves a gap as long as the request itself. Every request that
// arrives in that gap sees the same balance and is let through, so a team under
// load overshoots by the cost of everything in flight. Reserve closes the gap:
// the worst-case cost is set aside before the request is sent, and Commit swaps
// the reservation for the real cost.
type Ledger struct {
	mu    sync.Mutex
	clock clock.Clock
	naive bool
	teams map[string]*account
	file  *os.File
	out   *bufio.Writer
}

// New returns an empty ledger. With naive set it checks the balance without
// reserving, which exists so the difference can be measured.
func New(c clock.Clock, naive bool) *Ledger {
	return &Ledger{clock: c, naive: naive, teams: map[string]*account{}}
}

// AddTeam registers a team. capNano of zero means no cap. window is "day",
// "month" or empty for a budget that never resets.
func (l *Ledger) AddTeam(name string, capNano int64, window string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.teams[name] = &account{Usage: Usage{Team: name, CapNano: capNano}, window: window}
}

func period(t time.Time, window string) string {
	switch window {
	case "day":
		return t.UTC().Format("2006-01-02")
	case "month":
		return t.UTC().Format("2006-01")
	}
	return "all"
}

// roll starts a new period if the clock has moved into one.
func (l *Ledger) roll(a *account) {
	if p := period(l.clock.Now(), a.window); p != a.Period {
		a.Usage = Usage{Team: a.Team, CapNano: a.CapNano, Period: p, ReservedNano: a.ReservedNano}
	}
}

// Attach replays the ledger file into the current period and then appends to it.
func (l *Ledger) Attach(path string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 1 {
			var rec Record
			if json.Unmarshal(line, &rec) == nil {
				if a := l.teams[rec.Team]; a != nil {
					l.roll(a)
					if period(rec.Time, a.window) == a.Period {
						apply(a, rec)
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			f.Close()
			return err
		}
	}
	l.file, l.out = f, bufio.NewWriter(f)
	return nil
}

func apply(a *account, rec Record) {
	a.Requests++
	a.SpentNano += rec.CostNano
	a.SavedNano += rec.SavedNano
	a.PromptTokens += rec.PromptTokens
	a.CompletionTokens += rec.CompletionTokens
	if rec.Cache != "" && rec.Cache != "miss" {
		a.CacheHits++
	}
}

// Reserve sets aside estNano for a request about to be sent. It reports false
// if that would take the team past its cap.
func (l *Ledger) Reserve(team string, estNano int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.teams[team]
	l.roll(a)
	if a.CapNano == 0 {
		return true
	}
	if l.naive {
		return a.SpentNano < a.CapNano
	}
	if a.SpentNano+a.ReservedNano+estNano > a.CapNano {
		return false
	}
	a.ReservedNano += estNano
	return true
}

// Release returns a reservation for a request that cost nothing.
func (l *Ledger) Release(team string, estNano int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.release(l.teams[team], estNano)
}

func (l *Ledger) release(a *account, estNano int64) {
	if !l.naive && a.CapNano != 0 {
		a.ReservedNano = max(0, a.ReservedNano-estNano)
	}
}

// Commit replaces a reservation with what the request really cost and writes
// the record. Pass estNano of zero for a request that reserved nothing.
func (l *Ledger) Commit(estNano int64, rec Record) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.teams[rec.Team]; a != nil {
		l.roll(a)
		l.release(a, estNano)
		apply(a, rec)
	}
	if l.out != nil {
		line, _ := json.Marshal(rec)
		_, _ = l.out.Write(append(line, '\n'))
		_ = l.out.Flush()
	}
}

// Snapshot returns every team's usage, sorted by team name.
func (l *Ledger) Snapshot() []Usage {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Usage, 0, len(l.teams))
	for _, a := range l.teams {
		l.roll(a)
		out = append(out, a.Usage)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Team < out[j].Team })
	return out
}

// Close flushes the ledger file to disk.
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	_ = l.out.Flush()
	if err := l.file.Sync(); err != nil {
		l.file.Close()
		return err
	}
	return l.file.Close()
}
