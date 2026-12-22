package config

import (
	"slices"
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

func TestCleanupUnknownFieldsWithYAMLMerge(t *testing.T) {
	var plan struct {
		Defaults map[string]any `yaml:"defaults"`
		Cleanup  Cleanup        `yaml:"cleanup"`
	}
	data := "defaults: &defaults\n  timeout: 0s\n  on_timout: stop\ncleanup:\n  <<: *defaults\n"
	if err := yaml.Unmarshal([]byte(data), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Cleanup.WaitTimeout() != 0 || !slices.Equal(plan.Cleanup.UnknownFields(), []string{"on_timout"}) {
		t.Fatalf("unexpected merged cleanup policy: %+v", plan.Cleanup)
	}
}
