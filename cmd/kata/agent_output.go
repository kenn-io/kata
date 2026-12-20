package main

import (
	"fmt"
	"os"
	"strconv"

	"go.kenn.io/kata/internal/config"
)

const (
	// agentLineWidthOMP fits omp's default 768-byte cut on each output line.
	agentLineWidthOMP          = 720
	agentLineWidthMin          = 80
	agentIndexThresholdDefault = 16 << 10
	agentIndexThresholdMin     = 4 << 10
)

// agentOutputSettings shapes `kata show --agent` for the harness reading it.
// A zero lineWidth leaves lines whole; a zero indexThreshold never adds the
// inline comment index.
type agentOutputSettings struct{ lineWidth, indexThreshold int }

// resolveAgentOutput picks the settings from, in order, the environment,
// [agent_output] in config.toml, and the detected harness. Only omp cuts long
// output lines, so only its marker turns wrapping on. A value that is out of
// range or unreadable is reported through warn and skipped: these settings
// only change formatting and never stop a read.
func resolveAgentOutput(warn func(string)) agentOutputSettings {
	settings := agentOutputSettings{indexThreshold: agentIndexThresholdDefault}
	if os.Getenv("OMPCODE") == "1" {
		settings.lineWidth = agentLineWidthOMP
	}
	cfg, err := config.ReadAgentOutputConfig()
	if err != nil {
		warn("ignoring [agent_output]: " + err.Error())
	}
	apply := func(target *int, minimum int, configKey string, configValue *int, envKey string) {
		if configValue != nil {
			if validAgentOutputValue(*configValue, minimum) {
				*target = *configValue
			} else {
				warn(fmt.Sprintf("ignoring [agent_output] %s = %d: want 0 or a whole number of at least %d", configKey, *configValue, minimum))
			}
		}
		raw, ok := os.LookupEnv(envKey)
		if !ok || raw == "" {
			return
		}
		if value, err := strconv.Atoi(raw); err == nil && validAgentOutputValue(value, minimum) {
			*target = value
			return
		}
		warn(fmt.Sprintf("ignoring %s=%q: want 0 or a whole number of at least %d", envKey, raw, minimum))
	}
	apply(&settings.lineWidth, agentLineWidthMin, "line_width", cfg.LineWidth, "KATA_AGENT_LINE_WIDTH")
	apply(&settings.indexThreshold, agentIndexThresholdMin, "index_threshold", cfg.IndexThreshold, "KATA_AGENT_INDEX_THRESHOLD")
	return settings
}

func validAgentOutputValue(value, minimum int) bool {
	return value == 0 || value >= minimum
}
