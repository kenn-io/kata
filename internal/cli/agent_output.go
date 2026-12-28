package cli

import (
	"fmt"
	"os"
	"strconv"

	"go.kenn.io/kata/internal/config"
)

const (
	// agentLineWidthOMP fits omp's default 768-byte cut on each output line.
	agentLineWidthOMP = 720
	// AgentLineWidthMin is the smallest line width that agent output accepts,
	// other than 0 for no limit.
	AgentLineWidthMin          = 80
	agentIndexThresholdDefault = 16 << 10
	// AgentIndexThresholdMin is the smallest size at which long agent output gets
	// an index.
	AgentIndexThresholdMin = 4 << 10
)

// AgentOutputSettings shapes `kata show --agent` for the harness reading it.
// A zero LineWidth leaves lines whole; a zero IndexThreshold never adds the
// inline comment index.
type AgentOutputSettings struct{ LineWidth, IndexThreshold int }

// ResolveAgentOutput picks the settings from, in order, the environment,
// [agent_output] in config.toml, and the detected harness. Only omp cuts long
// output lines, so only its marker turns wrapping on. A value that is out of
// range or unreadable is reported through warn and skipped: these settings
// only change formatting and never stop a read.
func ResolveAgentOutput(warn func(string)) AgentOutputSettings {
	settings := AgentOutputSettings{IndexThreshold: agentIndexThresholdDefault}
	if os.Getenv("OMPCODE") == "1" {
		settings.LineWidth = agentLineWidthOMP
	}
	cfg, err := config.ReadAgentOutputConfig()
	if err != nil {
		warn("ignoring [agent_output]: " + err.Error())
	}
	apply := func(target *int, minimum int, configKey string, configValue *int, envKey string) {
		if configValue != nil {
			if ValidAgentOutputValue(*configValue, minimum) {
				*target = *configValue
			} else {
				warn(fmt.Sprintf("ignoring [agent_output] %s = %d: want 0 or a whole number of at least %d", configKey, *configValue, minimum))
			}
		}
		raw, ok := os.LookupEnv(envKey)
		if !ok || raw == "" {
			return
		}
		if value, err := strconv.Atoi(raw); err == nil && ValidAgentOutputValue(value, minimum) {
			*target = value
			return
		}
		warn(fmt.Sprintf("ignoring %s=%q: want 0 or a whole number of at least %d", envKey, raw, minimum))
	}
	apply(&settings.LineWidth, AgentLineWidthMin, "line_width", cfg.LineWidth, "KATA_AGENT_LINE_WIDTH")
	apply(&settings.IndexThreshold, AgentIndexThresholdMin, "index_threshold", cfg.IndexThreshold, "KATA_AGENT_INDEX_THRESHOLD")
	return settings
}

// ValidAgentOutputValue reports whether value is 0 or at least minimum.
func ValidAgentOutputValue(value, minimum int) bool {
	return value == 0 || value >= minimum
}
