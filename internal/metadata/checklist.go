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

// EditChecklist returns the replacement array and the affected item ID.
// Callers must guard the patch with the revision that supplied raw.
func EditChecklist(raw jsontext.Value, action, id, text string) (jsontext.Value, string, error) {
	if action == "add" || action == "rename" {
		text = strings.TrimSpace(text)
		if text == "" {
			return nil, "", errors.New("checklist text must not be blank")
		}
	}
	if action != "add" && !reULID.MatchString(id) {
		return nil, "", errors.New("expected a 26-character checklist item ID")
	}

	var items []ChecklistItem
	var err error
	if raw != nil {
		items, err = ParseChecklist(raw)
		if err != nil {
			return nil, "", err
		}
	}
	if action == "add" {
		id, err = uid.New()
		if err != nil {
			return nil, "", err
		}
		items = append(items, ChecklistItem{ID: id, Text: text})
	} else {
		index := -1
		for i, item := range items {
			if item.ID == id {
				if index != -1 {
					return nil, "", fmt.Errorf("duplicate checklist item ID %s", id)
				}
				index = i
			}
		}
		if index == -1 {
			return nil, "", fmt.Errorf("checklist item %s not found", id)
		}
		switch action {
		case "done", "undone":
			items[index].Done = action == "done"
		case "rename":
			items[index].Text = text
		case "remove":
			items = slices.Delete(items, index, index+1)
		default:
			return nil, "", fmt.Errorf("unknown checklist action %q", action)
		}
	}
	value, err := json.Marshal(items)
	return value, id, err
}
