package addon

import "testing"

func TestClassifyStderrHint_NeverReturnsRawLine(t *testing.T) {
	tests := []struct {
		line string
		want string
	}{
		{"FATAL: secret=tok123 failed", "error"},
		{"panic: runtime error at 0x1", "error"},
		{"WARN: retrying token=abc", "warn"},
		{"starting worker pid=12", "info"},
	}
	for _, tc := range tests {
		if got := classifyStderrHint(tc.line); got != tc.want {
			t.Fatalf("classifyStderrHint(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}
