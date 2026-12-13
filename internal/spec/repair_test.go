package spec

import "testing"

func TestWithoutDuplicateFieldRefs(t *testing.T) {
	s := validSpec()
	customer := &s.Resources[0].Behavior
	customer.ListFields = append(customer.ListFields, fixCustomerName)
	customer.SortableFields = []ID{fixCustomerName, fixCustomerName}
	customer.FilterableFields = []ID{fixCustomerName}
	invoice := &s.Resources[1].Behavior
	invoice.AggregatableFields = []ID{fixInvoiceTotal, fixInvoiceTotal}
	table := s.Pages[1].Table
	table.Columns = append(table.Columns, table.Columns[0])
	table.Filters = []ID{fixCustomerName, fixCustomerName}
	form := &FormConfig{Fields: []ID{fixInvoiceTotal, fixInvoicePaid, fixInvoiceTotal}}
	s.Pages[2].Type, s.Pages[2].Table, s.Pages[2].Form = PageResourceForm, nil, form

	diagnostics := Validate(s)
	if !diagnostics.OnlyDuplicateFieldRefs() {
		t.Fatalf("want only duplicate field references, got %s", diagnostics)
	}
	wantColumns := append([]ID(nil), table.Columns[:len(table.Columns)-1]...)

	repaired, err := WithoutDuplicateFieldRefs(s)
	if err != nil {
		t.Fatal(err)
	}
	if d := Validate(repaired); d != nil {
		t.Fatalf("repaired spec is invalid: %s", d)
	}
	if got := repaired.Pages[1].Table.Columns; !equalIDs(got, wantColumns) {
		t.Errorf("columns: got %v, want %v", got, wantColumns)
	}
	if got := repaired.Pages[2].Form.Fields; !equalIDs(got, []ID{fixInvoiceTotal, fixInvoicePaid}) {
		t.Errorf("form fields keep the first reference in order, got %v", got)
	}
	if got := repaired.Resources[1].Behavior.AggregatableFields; !equalIDs(got, []ID{fixInvoiceTotal}) {
		t.Errorf("aggregatable fields: got %v", got)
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
