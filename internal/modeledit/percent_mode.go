package modeledit

// The two ways a model's percentage metrics hold their values (core.model
// percent_mode, migration 208; owner decision 2026-12-13): percent units,
// 25 for 25% — every model made before the setting, and every package that
// does not name it — or fractions, 0.25 for 25%, as in Excel, which a model
// a developer creates starts in.
const (
	PercentUnits     = "units"
	PercentFractions = "fractions"
)

// PercentMode is m when it is one of the two, else "" (not a mode).
func PercentMode(m string) string {
	switch m {
	case PercentUnits, PercentFractions:
		return m
	}
	return ""
}
