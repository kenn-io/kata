package transcript

import (
	"encoding/json/v2"
	"errors"
)

// Header carries optional session provenance on issue mutations.
const Header = "X-Kata-Transcript"

// Stamp associates a transcript with the project selected by client policy.
type Stamp struct {
	Transcript
	Project string `json:"project,omitempty"`
}

// Encode bounds a validated header, dropping its locator first if needed.
func Encode(s Stamp) string {
	if s.Validate() != nil {
		return ""
	}
	b, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	if len(b) > 1024 {
		s.URL = ""
		b, err = json.Marshal(s)
	}
	if err != nil || len(b) > 1024 {
		return ""
	}
	return string(b)
}

// Decode rejects invalid or oversized provenance headers.
func Decode(value string) Stamp {
	var s Stamp
	if len(value) > 1024 || json.Unmarshal([]byte(value), &s) != nil || s.Validate() != nil {
		return Stamp{}
	}
	return s
}

type sessionVariable struct{ Agent, Name string }

var nativeSessionVariables = [...]sessionVariable{
	{"claude", "CLAUDE_CODE_SESSION_ID"},
	{"codex", "CODEX_THREAD_ID"},
	{"codex", "CODEX_SESSION_ID"},
}

// InferHarness returns the agent name when native session variables agree.
// Multiple session IDs can identify the same harness. Only transcript
// attachment needs to select a particular session.
func InferHarness(getenv func(string) string) string {
	if getenv("PI_SESSION_ID") != "" {
		return ""
	}
	var harness string
	for _, variable := range nativeSessionVariables {
		id := getenv(variable.Name)
		if id == "" {
			continue
		}
		session := Transcript{Agent: variable.Agent, SessionID: id}
		if session.Validate() != nil || (harness != "" && harness != variable.Agent) {
			return ""
		}
		harness = variable.Agent
	}
	return harness
}

// ErrAmbiguousSession indicates conflicting session environment variables.
var ErrAmbiguousSession = errors.New("ambiguous current session")

// Discover resolves the current named agent session without reading transcripts.
func Discover(getenv func(string) string, configured map[string]string) (*Transcript, string, error) {
	agent, id := getenv("KATA_TRANSCRIPT_AGENT"), getenv("KATA_TRANSCRIPT_SESSION_ID")
	source := ""
	if agent == "" && id == "" {
		variables := nativeSessionVariables[:]
		for a, n := range configured {
			variables = append(variables, sessionVariable{Agent: a, Name: n})
		}
		for _, v := range variables {
			value := getenv(v.Name)
			if value == "" {
				continue
			}
			if id != "" && (agent != v.Agent || id != value) {
				return nil, "", ErrAmbiguousSession
			}
			if id == "" {
				agent, id, source = v.Agent, value, v.Name
			}
		}
	}
	if agent == "" && id == "" {
		return nil, source, nil
	}
	ref := &Transcript{Agent: agent, SessionID: id}
	if err := ref.Validate(); err != nil {
		return nil, source, err
	}
	return ref, source, nil
}
