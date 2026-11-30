// Package config holds run configuration assembled from CLI flags, a plan, and
// env. See decisions/0005 (plans/backends) and 0006 (KB v2.0).
package config

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

type Cleanup struct {
	explicitTimeout bool
	Timeout         time.Duration `yaml:"timeout,omitempty"`
	OnGap           string        `yaml:"on_gap,omitempty"`
	OnTimeout       string        `yaml:"on_timeout,omitempty"`
}

const (
	CleanupStop     = "stop"
	CleanupContinue = "continue"
)

func (c *Cleanup) UnmarshalYAML(n *yaml.Node) error {
	type plain Cleanup
	var parsed plain
	if err := n.Decode(&parsed); err != nil {
		return err
	}
	*c = Cleanup(parsed)
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "timeout" {
			c.explicitTimeout = true
		}
	}
	return nil
}
func (c Cleanup) WaitTimeout() time.Duration {
	if c.Timeout == 0 && !c.explicitTimeout {
		return 30 * time.Minute
	}
	return c.Timeout
}

func (c Cleanup) Validate() error {
	if c.Timeout < 0 {
		return fmt.Errorf("cleanup.timeout must be nonnegative")
	}
	for key, action := range map[string]string{"on_gap": c.OnGap, "on_timeout": c.OnTimeout} {
		if action != "" && action != CleanupContinue && action != CleanupStop {
			return fmt.Errorf("cleanup.%s must be stop or continue", key)
		}
	}
	return nil
}

// Filter narrows which test requirements a run selects. Empty fields match all;
// fields are ANDed together, values within a field are ORed.
type Filter struct {
	Tools         []string
	IDs           []string // TR ids
	PartnerLevels []int
}

// ToolSchedule overrides a tool's built-in scheduling defaults for one run.
type ToolSchedule struct {
	ParallelSafe      *bool // nil => keep the ToolIntegration default
	ExclusivityGroups []string
}

// Variant is one named execution of a TR with additional parameter overrides.
type Variant struct {
	Name   string         `yaml:"name"`
	Params map[string]any `yaml:"params,omitempty"`
}

// Config is the resolved configuration for a run.
type Config struct {
	Cleanup        Cleanup
	CatalogPath    string
	ThresholdsPath string // public grading bundle; may be empty for catalog-only/list runs
	WorkDir        string
	Concurrency    int
	Filter         Filter

	// Scenario is an optional run label (e.g. "under-pressure", "idle") stamped
	// onto every verdict/measurement so runs of the same TR stay distinct when
	// their reports are merged. See ADR-0014.
	Scenario string

	// ExtraMetrics adds report-only metric selectors to every selected TR.
	ExtraMetrics []string
	// ReportMetrics adds report-only metric selectors by TR id.
	ReportMetrics map[string][]string

	// Overrides are per-TR tool param overrides (TR id -> params), merged onto
	// the TR before the run. See decisions/0005.
	Overrides map[string]map[string]any
	Variants  map[string][]Variant

	// Scheduling overrides a tool's built-in parallel-safety/exclusivity for
	// this run (tool name -> override). See decisions/0005 + 0006.
	Scheduling map[string]ToolSchedule
}
