// Package wait evaluates issue wait conditions shared by clients.
package wait

import (
	"bytes"
	"encoding/json/jsontext"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/notification"
)

// MaxConsecutiveFailures bounds transient retries for each issue.
const MaxConsecutiveFailures = 3

// DefaultPollInterval is the CLI's default cadence between retries.
const DefaultPollInterval = 2 * time.Second

// Evaluator retains the initial reply slot for one issue and recipient.
type Evaluator struct {
	baseline, answer jsontext.Value
	set              bool
}

// Eval reports whether an issue satisfies a wait condition.
func (e *Evaluator) Eval(mode, status, attention, key string, reply, answer jsontext.Value) (bool, string, *Change) {
	var slot jsontext.Value
	if mode == "reply" {
		slot = normalizedSlot(reply)
		answer = normalizedSlot(answer)
		if !e.set {
			e.baseline = bytes.Clone(slot)
			e.answer = bytes.Clone(answer)
			e.set = true
		}
	}
	if status == "closed" {
		return true, "closed", nil
	}
	switch mode {
	case "attention":
		if attention != "" && attention != "ok" {
			return true, "attention", nil
		}
	case "needs-human", "stuck":
		if attention == mode {
			return true, "attention", nil
		}
	case "reply":
		if len(answer) > 0 && !bytes.Equal(answer, e.answer) {
			v, invalidTeammate, err := notification.DecodeValue(answer)
			if err == nil && !invalidTeammate && v.Re != "" && db.ValidateCommentReply("", v.Re, v.Kind) == nil {
				return true, "reply", &Change{From: v.From, Teammate: v.Teammate, Kind: v.Kind, Re: v.Re}
			}
		}
		if bytes.Equal(slot, e.baseline) {
			return false, "", nil
		}
		v, _, _ := notification.DecodeValue(slot)
		automatic, _ := notification.ParseAutomatic(key, slot)
		return true, "reply", &Change{Automatic: string(automatic.Kind), Cleared: len(slot) == 0, From: v.From, Teammate: v.Teammate, Kind: v.Kind, Re: v.Re}
	}
	return false, "", nil
}

func normalizedSlot(raw jsontext.Value) jsontext.Value {
	slot := metadata.NormalizeJSON(raw)
	if string(slot) == "null" {
		return nil
	}
	return slot
}

// Change describes the notification or answer that woke a reply wait.
type Change struct {
	Automatic string `json:"automatic,omitempty"`
	Cleared   bool   `json:"cleared,omitzero"`
	From      string `json:"from,omitempty"`
	Teammate  string `json:"teammate,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Re        string `json:"re,omitempty"`
}
