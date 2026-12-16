package metadata

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/uid"
)

// ErrChecklistItemNotFound distinguishes a missing item from invalid input.
var ErrChecklistItemNotFound = errors.New("checklist item not found")

// ChecklistEdit holds one validated operation on an issue's checklist.
type ChecklistEdit struct {
	action, id, text string
}

// NewChecklistEdit validates caller input before either client resolves the issue.
func NewChecklistEdit(action, id, text string) (ChecklistEdit, error) {
	text = strings.TrimSpace(text)
	if (action == "add" || action == "rename") && text == "" {
		return ChecklistEdit{}, errors.New("checklist text must not be blank")
	}
	if action != "add" && !reULID.MatchString(id) {
		return ChecklistEdit{}, errors.New("expected a 26-character checklist item ID in uppercase Crockford base32")
	}
	return ChecklistEdit{action, id, text}, nil
}

// Apply returns the replacement array and the affected item ID.
// Callers must guard the patch with the revision that supplied raw.
func (edit ChecklistEdit) Apply(raw jsontext.Value) (jsontext.Value, string, error) {
	items := []ChecklistItem{}
	var err error
	if raw != nil {
		items, err = ParseChecklist(raw)
		if err != nil {
			return nil, "", err
		}
	}
	id := edit.id
	if edit.action == "add" {
		id, err = uid.New()
		if err != nil {
			return nil, "", err
		}
		items = append(items, ChecklistItem{ID: id, Text: &edit.text, Done: new(false)})
	} else {
		index, err := checklistIndex(items, id)
		if err != nil {
			return nil, "", err
		}
		switch edit.action {
		case "done", "undone":
			items[index].Done = new(edit.action == "done")
		case "rename":
			items[index].Text = &edit.text
		case "remove":
			items = slices.Delete(items, index, index+1)
		default:
			return nil, "", fmt.Errorf("unknown checklist action %q", edit.action)
		}
	}
	value, err := json.Marshal(items)
	return value, id, err
}

func checklistIndex(items []ChecklistItem, id string) (int, error) {
	index := -1
	for i, item := range items {
		if item.ID == id {
			if index != -1 {
				return -1, fmt.Errorf("duplicate checklist item ID %s", id)
			}
			index = i
		}
	}
	if index == -1 {
		return -1, fmt.Errorf("%w: %s", ErrChecklistItemNotFound, id)
	}
	return index, nil
}
