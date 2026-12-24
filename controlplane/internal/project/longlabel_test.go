package project

import (
	"strings"
	"testing"

	"github.com/gombit-dev/gombit-forge/internal/spec"
)

// TestDerivedNamesOfLongLabels: a label may be 120 characters and a name derived
// from it only 63, so the name is cut to fit, its collision suffix included.
// The user can't set these names, so an invalid one would refuse the label
// (#270).
func TestDerivedNamesOfLongLabels(t *testing.T) {
	word := strings.TrimSpace(strings.Repeat("Customer Account ", 5)) // 84 characters
	for _, label := range []string{
		word,
		strings.Repeat("a", 120),
		"9" + strings.Repeat("a", 119),
		// Cuts that land on a separator, with and without a suffix.
		strings.Repeat("a", 62) + " bbb", strings.Repeat("a", 59) + " bbb bbb", strings.Repeat("a", 57) + " bbb bbb",
	} {
		s := &spec.ProjectSpec{}
		r := &spec.Resource{}
		seen := map[string]bool{}
		check := func(kind, name string, valid bool) {
			t.Helper()
			if !valid {
				t.Errorf("%s of a %d-character label = %q (%d characters), not valid", kind, len(label), name, len(name))
			}
			if key := kind + " " + name; seen[key] {
				t.Errorf("%s %q given out twice", kind, name)
			} else {
				seen[key] = true
			}
		}
		// Eleven of each, so the suffix grows a digit.
		for range 11 {
			table := deriveStorageName(label, label, s)
			check("table", table, spec.IsStorageName(table))
			s.Resources = append(s.Resources, &spec.Resource{StorageName: table})

			slug := derivePageSlug(label, s)
			check("slug", slug, spec.IsSlug(slug))
			s.Pages = append(s.Pages, &spec.Page{Slug: slug})

			column := deriveFieldStorageName(label, r)
			check("column", column, spec.IsStorageName(column))
			r.Fields = append(r.Fields, &spec.Field{StorageName: column})

			key := deriveForeignKeyName(label, r)
			check("column", key, spec.IsStorageName(key) && strings.HasSuffix(key, "_id"))
			r.Fields = append(r.Fields, &spec.Field{StorageName: key})
		}
	}
}

// TestDerivedNamesKeepTheirForm: names that already fit are what they always were.
func TestDerivedNamesKeepTheirForm(t *testing.T) {
	s := &spec.ProjectSpec{
		Resources: []*spec.Resource{{StorageName: "orders"}},
		Pages:     []*spec.Page{{Slug: "orders"}, {Slug: "orders-2"}},
	}
	r := &spec.Resource{Fields: []*spec.Field{{StorageName: "total"}, {StorageName: "customer_id"}}}
	for got, want := range map[string]string{
		deriveStorageName("Orders", "Order", s):            "orders_2",
		derivePageSlug("Orders", s):                        "orders-3",
		deriveFieldStorageName("Total", r):                 "total_2",
		deriveForeignKeyName("Customer", r):                "customer_2_id",
		deriveForeignKeyName("Owner", r):                   "owner_id",
		deriveFieldStorageName(strings.Repeat("a", 63), r): strings.Repeat("a", 63),
		deriveForeignKeyName(strings.Repeat("a", 60), r):   strings.Repeat("a", 60) + "_id",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
