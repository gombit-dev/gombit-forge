package project

import (
	"testing"

	"github.com/gombit-dev/gombit-forge/internal/spec"
)

// TestDerivedNamesCanonicallyEquivalentLabels: a label and its NFD
// decomposition (common in text pasted from macOS) look identical, so every
// frozen name minted from it must agree, not only the code symbol: the table,
// column, foreign-key and page-slug names are frozen at mint time too. Before
// the folds composed the label first, an accented "Resumes" in NFD derived
// re_sume_s where NFC derived r_sum_s. The NFC spelling keeps the name it
// derived before, so composing moves no name minted from an already-composed
// label. The labels are written as escapes so an editor cannot silently
// normalize them.
func TestDerivedNamesCanonicallyEquivalentLabels(t *testing.T) {
	for _, c := range []struct{ nfc, nfd, snake, kebab string }{
		{"R\u00e9sum\u00e9s", "Re\u0301sume\u0301s", "r_sum_s", "r-sum-s"},
		{"Caf\u00e9", "Cafe\u0301", "caf", "caf"},
		{"Cr\u00e8me br\u00fbl\u00e9e", "Cre\u0300me bru\u0302le\u0301e", "cr_me_br_l_e", "cr-me-br-l-e"},
		{"\u00c4rger", "A\u0308rger", "rger", "rger"},
	} {
		empty := &spec.ProjectSpec{}
		res := &spec.Resource{}
		for _, d := range []struct {
			name   string
			derive func(string) string
			want   string
		}{
			{"deriveStorageName", func(l string) string { return deriveStorageName(l, l, empty) }, c.snake},
			{"deriveFieldStorageName", func(l string) string { return deriveFieldStorageName(l, res) }, c.snake},
			{"deriveForeignKeyName", func(l string) string { return deriveForeignKeyName(l, res) }, c.snake + "_id"},
			{"derivePageSlug", func(l string) string { return derivePageSlug(l, empty) }, c.kebab},
		} {
			for _, label := range []string{c.nfc, c.nfd} {
				if got := d.derive(label); got != d.want {
					t.Errorf("%s(%+q) = %q, want %q", d.name, label, got, d.want)
				}
			}
		}
	}
}
