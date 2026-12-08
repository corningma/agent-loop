package core

// EstimateTokensShim exposes the model package's estimator to core tests
// without creating an import cycle.
func EstimateTokensShim(s string) int { return EstimateTokensLocal(s) }

// EstimateTokensLocal mirrors model.EstimateTokens.
func EstimateTokensLocal(s string) int {
	if s == "" {
		return 0
	}
	ascii, other := 0, 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			other++
		}
	}
	return (ascii+3)/4 + other
}
