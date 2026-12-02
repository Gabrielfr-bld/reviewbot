package review

import (
	"math"

	"github.com/Gabrielfr-bld/reviewbot/internal/finding"
)

// RiskLevel buckets the risk score.
type RiskLevel string

// Risk levels.
const (
	RiskLow      RiskLevel = "low"
	RiskMedium   RiskLevel = "medium"
	RiskHigh     RiskLevel = "high"
	RiskCritical RiskLevel = "critical"
)

var severityWeight = map[finding.Severity]float64{
	finding.Info:     0,
	finding.Low:      1,
	finding.Medium:   3,
	finding.High:     8,
	finding.Critical: 20,
}

// RiskScore turns findings into a 0-100 score and a level.
//
// The score is computed in code rather than asked from the model so it is
// deterministic, explainable ("2 high + 1 medium") and cannot be talked up or
// down by text in the PR. Weights grow faster than linearly with severity and
// the curve saturates, so one critical issue outweighs many nits and the score
// never exceeds 100.
func RiskScore(findings []finding.Finding) (int, RiskLevel) {
	points := 0.0
	worst := finding.Info
	for _, f := range findings {
		points += severityWeight[f.Severity]
		if f.Severity.Rank() > worst.Rank() {
			worst = f.Severity
		}
	}
	score := int(math.Round(100 * (1 - math.Exp(-points/15))))

	level := RiskLow
	switch {
	case score >= 85:
		level = RiskCritical
	case score >= 60:
		level = RiskHigh
	case score >= 25:
		level = RiskMedium
	}
	// A single critical finding makes the PR at least high risk.
	if worst == finding.Critical && (level == RiskLow || level == RiskMedium) {
		level = RiskHigh
	}
	return score, level
}
