package config

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestCleanupTimeout(t *testing.T) {
	for _, tc := range []struct {
		plan string
		want time.Duration
	}{{"{}", 30 * time.Minute}, {"timeout: 0s", 0}, {"timeout: 15s", 15 * time.Second}} {
		var policy Cleanup
		if err := yaml.Unmarshal([]byte(tc.plan), &policy); err != nil {
			t.Fatal(err)
		}
		if got := policy.WaitTimeout(); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.plan, got, tc.want)
		}
	}
}
