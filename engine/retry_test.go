package engine

import (
	"testing"
	"time"
)

func TestComputeBackoff_Fixed(t *testing.T) {
	cfg := RetryConfig{BackoffType: "fixed", BackoffBase: 3 * time.Second, BackoffMax: 10 * time.Second}
	for _, attempt := range []int{1, 2, 3, 5} {
		d := ComputeBackoff(cfg, attempt)
		if d != 3*time.Second {
			t.Errorf("attempt %d: expected 3s, got %v", attempt, d)
		}
	}
}

func TestComputeBackoff_Exponential(t *testing.T) {
	cfg := RetryConfig{BackoffType: "exponential", BackoffBase: 1 * time.Second, BackoffMax: 60 * time.Second}
	tests := []struct {
		attempt  int
		expected time.Duration
	}{
		{1, 1 * time.Second}, // 1 * 2^0
		{2, 2 * time.Second}, // 1 * 2^1
		{3, 4 * time.Second}, // 1 * 2^2
		{4, 8 * time.Second}, // 1 * 2^3
	}
	for _, tt := range tests {
		d := ComputeBackoff(cfg, tt.attempt)
		if d != tt.expected {
			t.Errorf("attempt %d: expected %v, got %v", tt.attempt, tt.expected, d)
		}
	}
}

func TestComputeBackoff_Linear(t *testing.T) {
	cfg := RetryConfig{BackoffType: "linear", BackoffBase: 2 * time.Second, BackoffMax: 20 * time.Second}
	tests := []struct {
		attempt  int
		expected time.Duration
	}{
		{1, 2 * time.Second},
		{2, 4 * time.Second},
		{3, 6 * time.Second},
	}
	for _, tt := range tests {
		d := ComputeBackoff(cfg, tt.attempt)
		if d != tt.expected {
			t.Errorf("attempt %d: expected %v, got %v", tt.attempt, tt.expected, d)
		}
	}
}

func TestComputeBackoff_MaxCap(t *testing.T) {
	cfg := RetryConfig{BackoffType: "exponential", BackoffBase: 10 * time.Second, BackoffMax: 30 * time.Second}
	d := ComputeBackoff(cfg, 5) // 10 * 2^4 = 160s, capped at 30s
	if d != 30*time.Second {
		t.Errorf("expected 30s cap, got %v", d)
	}
}

func TestComputeBackoff_ZeroAttempt(t *testing.T) {
	cfg := RetryConfig{BackoffType: "fixed", BackoffBase: 5 * time.Second}
	d := ComputeBackoff(cfg, 0)
	if d != 0 {
		t.Errorf("expected 0 for attempt 0, got %v", d)
	}
}
