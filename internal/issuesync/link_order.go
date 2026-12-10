package issuesync

import "go.kenn.io/kata/internal/db"

// OrderItemsForLinkTargets places link targets before the items that link to
// them, keeping the original order otherwise. Cycles keep their input order.
func OrderItemsForLinkTargets(items []db.ImportItem) []db.ImportItem {
	if len(items) < 2 {
		return items
	}
	byExternalID := make(map[string]int, len(items))
	for i, item := range items {
		byExternalID[item.ExternalID] = i
	}
	ordered := make([]db.ImportItem, 0, len(items))
	state := make([]uint8, len(items))
	var visit func(int)
	visit = func(i int) {
		switch state[i] {
		case 2:
			return
		case 1:
			return
		}
		state[i] = 1
		for _, link := range items[i].Links {
			if targetIndex, ok := byExternalID[link.TargetExternalID]; ok {
				visit(targetIndex)
			}
		}
		state[i] = 2
		ordered = append(ordered, items[i])
	}
	for i := range items {
		visit(i)
	}
	return ordered
}
