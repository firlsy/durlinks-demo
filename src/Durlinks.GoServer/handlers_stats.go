package main

import "net/http"

// handleStats GET /api/admin/stats
// Single implementation in queryStatsMap (shared with the dashboard SSR
// and the export package) so the two surfaces can never drift apart.
func (a *App) handleStats(w http.ResponseWriter, r *http.Request) {
	stats, err := a.queryStatsMap()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, stats)
}
