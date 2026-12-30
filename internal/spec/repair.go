package spec

import "strings"

// behaviorFieldRefList describes one field-ID list on ResourceBehavior. Both
// validation and legacy duplicate-ref repair iterate this table so the two
// cannot drift.
type behaviorFieldRefList struct {
	name string
	ids  func(*ResourceBehavior) *[]ID
}

var behaviorFieldRefLists = []behaviorFieldRefList{
	{"list_fields", func(b *ResourceBehavior) *[]ID { return &b.ListFields }},
	{"searchable_fields", func(b *ResourceBehavior) *[]ID { return &b.SearchableFields }},
	{"sortable_fields", func(b *ResourceBehavior) *[]ID { return &b.SortableFields }},
	{"filterable_fields", func(b *ResourceBehavior) *[]ID { return &b.FilterableFields }},
	{"aggregatable_fields", func(b *ResourceBehavior) *[]ID { return &b.AggregatableFields }},
}

// pageFieldRefList describes one field-ID list on a Page configuration block.
// ids returns nil when the page does not carry that block.
type pageFieldRefList struct {
	name string
	ids  func(*Page) *[]ID
}

var pageFieldRefLists = []pageFieldRefList{
	{"table.columns", func(p *Page) *[]ID {
		if p.Table == nil {
			return nil
		}
		return &p.Table.Columns
	}},
	{"table.filters", func(p *Page) *[]ID {
		if p.Table == nil {
			return nil
		}
		return &p.Table.Filters
	}},
	{"form.fields", func(p *Page) *[]ID {
		if p.Form == nil {
			return nil
		}
		return &p.Form.Fields
	}},
}

// WithRequiredFormFields returns a copy of a stored revision with missing
// required fields appended in resource order for ABI comparison only.
func WithRequiredFormFields(s *ProjectSpec) (*ProjectSpec, error) {
	out, err := s.Clone()
	if err != nil {
		return nil, err
	}
	for _, page := range out.Pages {
		if page == nil || page.Form == nil {
			continue
		}
		if resource := out.FindResource(page.Resource); resource != nil {
			for _, field := range missingFormFields(page, resource) {
				page.Form.Fields = append(page.Form.Fields, field.ID)
			}
		}
	}
	return out, nil
}

// WithoutDuplicateFieldRefs returns a copy of s in which every behavior list,
// table column list, table filter list and form field list keeps only the
// first reference to each field, in authored order. Revisions saved before
// CodeDuplicateFieldRef was reported can repeat a field within one list. The
// copy lets such a revision be classified against an edit and built or exported
// without breaking frozen historical revisions. s is not modified.
func WithoutDuplicateFieldRefs(s *ProjectSpec) (*ProjectSpec, error) {
	out, err := s.Clone()
	if err != nil {
		return nil, err
	}
	for _, resource := range out.Resources {
		if resource == nil {
			continue
		}
		for _, list := range behaviorFieldRefLists {
			ids := list.ids(&resource.Behavior)
			*ids = firstFieldRefs(*ids)
		}
	}
	for _, page := range out.Pages {
		if page == nil {
			continue
		}
		for _, list := range pageFieldRefLists {
			if ids := list.ids(page); ids != nil {
				*ids = firstFieldRefs(*ids)
			}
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

// WithoutEdgeApostropheDefaults returns a copy of s in which every string or
// text default that GORM would trim has its leading and trailing apostrophes
// removed, and every enum default that GORM would trim is cleared. Revisions
// saved before edge-apostrophe defaults were reported can still be classified,
// built and exported; GORM already trimmed these values, so the stored schema
// does not change for string and text defaults. An enum default has to be one
// of the declared values, so trimming it would make it invalid; clearing it
// drops a default the enum does not accept anyway. s is not modified.
func WithoutEdgeApostropheDefaults(s *ProjectSpec) (*ProjectSpec, error) {
	out, err := s.Clone()
	if err != nil {
		return nil, err
	}
	for _, resource := range out.Resources {
		if resource == nil {
			continue
		}
		for _, field := range resource.Fields {
			if field == nil || field.Default == nil {
				continue
			}
			switch field.Type {
			case TypeString, TypeText, TypeEnum:
			default:
				continue
			}
			value := *field.Default
			if !hasTrimmedEdgeApostrophe(value) {
				continue
			}
			if field.Type == TypeEnum {
				field.Default = nil
				continue
			}
			trimmed := strings.Trim(value, "'")
			field.Default = &trimmed
		}
	}
	return out, nil
}
