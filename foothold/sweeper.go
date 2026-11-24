package foothold

// Heartbeat sweeper. ClaimDueFootholds atomically reserves rows whose
// next_seen has passed (pushing next_seen forward with jitter), so the loop only
// ever probes a bounded batch and two processes never fight over the same row.
//
// No LLM involvement: a sweep is pure network I/O with a hard timeout, which
// keeps "is the foothold still alive" cheap enough to run every 30 seconds.

import (
	"context"
	"log"
	"time"

	"github.com/sebastian93921/artifex/db"
)

// Sweeper drives the heartbeat loop.
type Sweeper struct {
	DB          *db.DB
	Prober      *Prober
	Interval    time.Duration
	Concurrency int
	Batch       int
	// PruneEvery is how many ticks between beat-window prunes.
	PruneEvery int
	// KeepBeats is the retained window per foothold.
	KeepBeats int
}

// NewSweeper returns a sweeper with production defaults.
func NewSweeper(d *db.DB, p *Prober) *Sweeper {
	if p == nil {
		p = NewProber()
	}
	return &Sweeper{
		DB:          d,
		Prober:      p,
		Interval:    30 * time.Second,
		Concurrency: 8,
		Batch:       32,
		PruneEvery:  20,
		KeepBeats:   200,
	}
}

// Run blocks until ctx is cancelled. The first sweep happens immediately so a
// restart does not wait a full interval.
func (s *Sweeper) Run(ctx context.Context) {
	if s == nil || s.DB == nil {
		return
	}
	interval := s.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	log.Printf("[foothold] heartbeat sweeper started (interval=%s, batch=%d)", interval, s.Batch)
	defer log.Printf("[foothold] heartbeat sweeper stopped")

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	ticks := 0
	for {
		s.Tick(ctx)
		ticks++
		if s.PruneEvery > 0 && ticks%s.PruneEvery == 0 {
			if err := s.DB.PruneFootholdBeats(s.KeepBeats); err != nil {
				log.Printf("[foothold] prune beats: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs one claim-and-probe pass and returns how many rows were probed.
func (s *Sweeper) Tick(ctx context.Context) int {
	batch := s.Batch
	if batch <= 0 {
		batch = 32
	}
	rows, err := s.DB.ClaimDueFootholds(batch)
	if err != nil {
		log.Printf("[foothold] claim due: %v", err)
		return 0
	}
	if len(rows) == 0 {
		return 0
	}
	conc := s.Concurrency
	if conc <= 0 {
		conc = 8
	}
	sem := make(chan struct{}, conc)
	done := make(chan struct{}, len(rows))
	for _, f := range rows {
		f := f
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; done <- struct{}{} }()
			res := s.Prober.Probe(ctx, TargetFromFoothold(f))
			updated, err := s.DB.RecordFootholdBeat(f.ID, res.OK, res.LatencyMS, res.Detail)
			if err != nil {
				log.Printf("[foothold] record beat %d: %v", f.ID, err)
				return
			}
			// A status change (active -> dormant -> lost) moves both scores: a
			// failing heartbeat is itself a blue-team signal. Re-grade so the
			// ledger never shows a stale tier next to a dead host.
			if updated != nil && updated.Status != f.Status {
				if _, gErr := ApplyRulesGrade(s.DB, f.ID); gErr != nil {
					log.Printf("[foothold] re-grade %d: %v", f.ID, gErr)
				}
			}
		}()
	}
	for range rows {
		<-done
	}
	return len(rows)
}
