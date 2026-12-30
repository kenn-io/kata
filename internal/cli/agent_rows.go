package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

// AgentField is one key and value in a line of agent output. A nil value means
// the field is absent.
type AgentField struct {
	Name  string
	Value *string
	prose bool
}

// AgentRowField returns a field with value.
func AgentRowField(name, value string) AgentField {
	return AgentField{Name: name, Value: &value}
}

// Text marks the field as prose, such as a title or a message. See AgentText.
func (f AgentField) Text() AgentField {
	f.prose = true
	return f
}

// AgentOptionalRowField returns a field that is absent when value is nil or
// empty.
func AgentOptionalRowField(name string, value *string) AgentField {
	if value == nil || *value == "" {
		return AgentField{Name: name}
	}
	return AgentField{Name: name, Value: value}
}

// AgentRowIntField returns a field that is absent when value is nil.
func AgentRowIntField(name string, value *int64) AgentField {
	if value == nil {
		return AgentField{Name: name}
	}
	s := fmt.Sprint(*value)
	return AgentField{Name: name, Value: &s}
}

// AgentRowFloatField returns a field with the given number of decimals.
func AgentRowFloatField(name string, value float64, decimals int) AgentField {
	s := strconv.FormatFloat(value, 'f', decimals, 64)
	return AgentField{Name: name, Value: &s}
}

// AgentRowListField returns a comma-separated field that is absent when values
// is empty.
func AgentRowListField(name string, values []string) AgentField {
	if len(values) == 0 {
		return AgentField{Name: name}
	}
	s := strings.Join(values, ",")
	return AgentField{Name: name, Value: &s}
}

// WriteAgentKVRow writes one list row of agent output.
func WriteAgentKVRow(w io.Writer, fields ...AgentField) error {
	return writeAgentFieldLine(w, "-", fields...)
}

// WriteAgentOKLine emits the agent success header for command followed by
// its key=value fields, so the first token is always OK.
func WriteAgentOKLine(w io.Writer, command string, fields ...AgentField) error {
	return writeAgentFieldLine(w, "OK "+command, fields...)
}

func writeAgentFieldLine(w io.Writer, lead string, fields ...AgentField) error {
	if _, err := fmt.Fprint(w, lead); err != nil {
		return err
	}
	for _, f := range fields {
		if f.Value == nil {
			continue
		}
		value := AgentValue(*f.Value)
		if f.prose {
			value = AgentText(*f.Value)
		}
		if _, err := fmt.Fprintf(w, " %s=%s", f.Name, value); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w)
	return err
}
