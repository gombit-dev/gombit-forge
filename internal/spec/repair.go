package spec

// WithoutDuplicateFieldRefs returns a copy of s in which every behavior list,
// table column list, table filter list and form field list keeps only the
// first reference to each field, in authored order. Revisions saved before
// CodeDuplicateFieldRef was reported can repeat a field within one list. The
// copy lets such a revision be compared with an edit that removes the repeats.
// s is not modified.
func WithoutDuplicateFieldRefs(s *ProjectSpec) (*ProjectSpec, error) {
	out, err := s.Clone()
	if err != nil {
		return nil, err
	}
	for _, resource := range out.Resources {
		if resource == nil {
			continue
		}
		behavior := &resource.Behavior
		behavior.ListFields = firstFieldRefs(behavior.ListFields)
		behavior.SearchableFields = firstFieldRefs(behavior.SearchableFields)
		behavior.SortableFields = firstFieldRefs(behavior.SortableFields)
		behavior.FilterableFields = firstFieldRefs(behavior.FilterableFields)
		behavior.AggregatableFields = firstFieldRefs(behavior.AggregatableFields)
	}
	for _, page := range out.Pages {
		if page == nil {
			continue
		}
		if page.Table != nil {
			page.Table.Columns = firstFieldRefs(page.Table.Columns)
			page.Table.Filters = firstFieldRefs(page.Table.Filters)
		}
		if page.Form != nil {
			page.Form.Fields = firstFieldRefs(page.Form.Fields)
		}
	}
	return out, nil
}

// OnlyDuplicateFieldRefs reports whether ds is non-empty and every diagnostic
// in it is a CodeDuplicateFieldRef.
func (ds Diagnostics) OnlyDuplicateFieldRefs() bool {
	if len(ds) == 0 {
		return false
	}
	for _, diagnostic := range ds {
		if diagnostic.Code != CodeDuplicateFieldRef {
			return false
		}
	}
	return true
}

func firstFieldRefs(ids []ID) []ID {
	if len(ids) < 2 {
		return ids
	}
	seen := make(map[ID]bool, len(ids))
	kept := make([]ID, 0, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		kept = append(kept, id)
	}
	return kept
}
