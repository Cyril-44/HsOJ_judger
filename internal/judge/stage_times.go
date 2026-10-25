package judge

// Missing values identify historical/ordinary single-process results. When
// provided, participant CPU times are nonnegative and sum exactly to time_ms.
func validStageTimes(total int64, a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || *a < 0 || *a > total {
		return false
	}
	if b == nil {
		return total == *a
	}
	return *b >= 0 && *b == total-*a
}
