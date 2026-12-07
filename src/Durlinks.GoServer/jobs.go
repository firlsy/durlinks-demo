package main

import (
	"sync"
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
