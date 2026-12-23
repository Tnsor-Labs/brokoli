package engine

import (
	"math"
	"time"
)

// RetryConfig is how long to wait between the attempts of a node.
type RetryConfig struct {
	BackoffType string        // "fixed", "exponential", "linear"
	BackoffBase time.Duration // base delay (e.g., 2s)
	BackoffMax  time.Duration // max delay cap (e.g., 60s)
}

// ComputeBackoff returns the delay for the given attempt number.
func ComputeBackoff(cfg RetryConfig, attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}
	var delay time.Duration
	switch cfg.BackoffType {
	case "exponential":
		delay = cfg.BackoffBase * time.Duration(math.Pow(2, float64(attempt-1)))
	case "linear":
		delay = cfg.BackoffBase * time.Duration(attempt)
	default: // "fixed"
		delay = cfg.BackoffBase
	}
	if cfg.BackoffMax > 0 && delay > cfg.BackoffMax {
		delay = cfg.BackoffMax
	}
	return delay
}
