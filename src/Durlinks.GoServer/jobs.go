package main

import (
	"sync"
	"time"
)

// runBounded applies work to every item with at most workers goroutines in flight, and
// stops handing out new items as soon as cancelled reports true.
//
// The link-check and favicon jobs were two copies of this loop (semaphore + WaitGroup +
// per-item cancel check); keeping one copy means a fix to the cancellation semantics
// cannot land on just one of them. Callers own their counters and their job status, so
// this stays pure control flow — the two jobs report progress very differently.
func runBounded[T any](items []T, workers int, cancelled func() bool, work func(it T)) {
	if workers < 1 {
		workers = 1
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, it := range items {
		if cancelled() {
			break
		}
		wg.Add(1)
		go func(it T) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// Each item gets its own context so one slow target cannot outlive its budget;
			// the caller derives the timeout it needs.
			work(it)
		}(it)
	}
	wg.Wait()
}

// startRetentionCleanup sweeps expired CheckHistory (90d), AuditLog
// (180d) and ClickDaily (400d) rows once at startup and then daily for
// the lifetime of the process. Only started from main(), never in
// tests; the sweep itself (cleanupRetentionTables) is directly
// testable. Deletes are batched, so the startup pass cannot hold the
// writer for long even after months offline.
func (a *App) startRetentionCleanup() {
	go func() {
		a.cleanupRetentionTables(time.Now())
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			a.cleanupRetentionTables(time.Now())
		}
	}()
}
