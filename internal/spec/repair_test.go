package spec

import "testing"

func TestWithoutDuplicateFieldRefs(t *testing.T) {
	s := validSpec()
	customer := &s.Resources[0].Behavior
	customer.SortableFields = []ID{fixCustomerName}
	customer.FilterableFields = []ID{fixCustomerName}
	invoice := &s.Resources[1].Behavior
	invoice.AggregatableFields = []ID{fixInvoiceTotal}
	table := s.Pages[1].Table
	table.Filters = []ID{fixCustomerName}
	form := &FormConfig{Fields: []ID{fixInvoiceTotal, fixInvoiceCustomer}}
	s.Pages[2].Type, s.Pages[2].Table, s.Pages[2].Form = PageResourceForm, nil, form

	if d := Validate(s); d != nil {
		t.Fatalf("seed spec must be valid before adding repeats: %s", d)
	}

	// Add a repeat to every entry in both accessor tables so dropping any
	// single list from WithoutDuplicateFieldRefs fails this test.
	wantBehavior := make(map[string][]ID, len(behaviorFieldRefLists))
	for _, list := range behaviorFieldRefLists {
		target := customer
		if list.name == "aggregatable_fields" {
			target = invoice
		}
		ids := list.ids(target)
		if len(*ids) == 0 {
			t.Fatalf("seed behavior.%s must be non-empty", list.name)
		}
		wantBehavior[list.name] = append([]ID(nil), (*ids)...)
		*ids = append(*ids, (*ids)[0])
	}

	wantPage := make(map[string][]ID, len(pageFieldRefLists))
	for _, list := range pageFieldRefLists {
		page := s.Pages[1]
		if list.name == "form.fields" {
			page = s.Pages[2]
		}
		ids := list.ids(page)
		if ids == nil || len(*ids) == 0 {
			t.Fatalf("seed page.%s must be non-empty", list.name)
		}
		wantPage[list.name] = append([]ID(nil), (*ids)...)
		*ids = append(*ids, (*ids)[0])
	}

	diagnostics := Validate(s)
	wantCount := len(behaviorFieldRefLists) + len(pageFieldRefLists)
	if len(diagnostics) != wantCount {
		t.Fatalf("want %d duplicate diagnostics (one per field-ref list), got %d: %s", wantCount, len(diagnostics), diagnostics)
	}
	if !diagnostics.OnlyDuplicateFieldRefs() {
		t.Fatalf("want only duplicate field references, got %s", diagnostics)
	}

	repaired, err := WithoutDuplicateFieldRefs(s)
	if err != nil {
		t.Fatal(err)
	}
	if d := Validate(repaired); d != nil {
		t.Fatalf("repaired spec is invalid: %s", d)
	}
	for _, list := range behaviorFieldRefLists {
		target := &repaired.Resources[0].Behavior
		if list.name == "aggregatable_fields" {
			target = &repaired.Resources[1].Behavior
		}
		if got := *list.ids(target); !equalIDs(got, wantBehavior[list.name]) {
			t.Errorf("behavior.%s: got %v, want %v", list.name, got, wantBehavior[list.name])
		}
	}
	for _, list := range pageFieldRefLists {
		page := repaired.Pages[1]
		if list.name == "form.fields" {
			page = repaired.Pages[2]
		}
		if got := *list.ids(page); !equalIDs(got, wantPage[list.name]) {
			t.Errorf("page.%s: got %v, want %v", list.name, got, wantPage[list.name])
		}
	}
	// The input still carries its repeats.
	if Validate(s) == nil {
		t.Error("WithoutDuplicateFieldRefs modified its input")
	}
}

func TestOnlyDuplicateFieldRefs(t *testing.T) {
	duplicate := Diagnostic{Code: CodeDuplicateFieldRef}
	dangling := Diagnostic{Code: CodeDanglingRef}
	for _, tt := range []struct {
		name string
		ds   Diagnostics
		want bool
	}{
		{"valid", nil, false},
		{"duplicates", Diagnostics{duplicate, duplicate}, true},
		{"mixed", Diagnostics{duplicate, dangling}, false},
	} {
		if got := tt.ds.OnlyDuplicateFieldRefs(); got != tt.want {
			t.Errorf("%s: got %t, want %t", tt.name, got, tt.want)
		}
	}
}

func equalIDs(a, b []ID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
