// Package triage reads ATor's swarm triage feed.
package triage

import "math"

const (
	DangerDead       = "dead"
	DangerCritical   = "critical"
	DangerEndangered = "endangered"
	DangerHealthy    = "healthy"
)

type Row struct {
	BTIH         string  `json:"btih"`
	Name         string  `json:"name"`
	Group        string  `json:"group"`
	Source       string  `json:"source"`
	DataSizeGB   float64 `json:"data_size_gb"`
	IsMetadata   bool    `json:"is_metadata"`
	LiveSeeders  int     `json:"live_seeders"`
	LiveLeechers int     `json:"live_leechers"`
	PrevSeeders  int     `json:"prev_seeders"`
	Danger       string  `json:"danger"`
	AnnaScore    float64 `json:"anna_score"`
	Magnet       string  `json:"magnet"`
	AASeeding    bool    `json:"aa_seeding"`
	Obsolete     bool    `json:"obsolete"`
	Trend        string  `json:"trend"`
	SwarmState   string  `json:"swarm_state"` // absent in current feeds
}

// SizeBytes assumes the feed's GB figure is GiB and rounds up, since sizes
// are rounded to 0.01; undercounting would overfill the budget.
func (r Row) SizeBytes() int64 {
	if r.DataSizeGB <= 0 {
		return 0
	}
	return int64(math.Ceil((r.DataSizeGB + 0.005) * (1 << 30)))
}
