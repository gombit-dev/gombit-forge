package spec

import "testing"

// TestNormalizeADRExamples pins the four examples ADR-001 §6 gives by name, so
// the documented behaviour and the code cannot drift apart.
func TestNormalizeADRExamples(t *testing.T) {
	cases := []struct{ label, want string }{
		{"email", "Email"},
		{"contact email", "ContactEmail"},
		{"created-at", "CreatedAt"},
		{"2 factor enabled", "TwoFactorEnabled"},
	}
	for _, c := range cases {
		got, ok := Normalize(c.label)
		if !ok || got != c.want {
			t.Errorf("Normalize(%q) = (%q, %v), want (%q, true)", c.label, got, ok, c.want)
		}
	}
}

func TestNormalizeExact(t *testing.T) {
	cases := []struct{ label, want string }{
		// separators of every kind collapse into word boundaries
		{"first name", "FirstName"},
		{"first_name", "FirstName"},
		{"first-name", "FirstName"},
		{"hello, world!", "HelloWorld"},
		{"a.b.c", "ABC"},
		{"  spaced  out  ", "SpacedOut"},
		// camelCase input splits the same as separated input
		{"createdAt", "CreatedAt"},
		{"firstName", "FirstName"},
		// acronyms (all-caps runs) are preserved, not lower-cased
		{"API key", "APIKey"},
		{"EMAIL", "EMAIL"},
		// single letters and already-valid identifiers
		{"a", "A"},
		{"Customer", "Customer"},
		// leading digits are spelled (whole run) so the identifier is legal and
		// the number is preserved, not altered
		{"2", "Two"},
		{"2 factor", "TwoFactor"},
		{"42", "FourTwo"},
		{"42 units", "FourTwoUnits"},
		{"8ball", "Eightball"},
		{"version 2", "Version2"}, // trailing digit is fine as-is
		// Go keywords are only lower-case; PascalCase never collides
		{"type", "Type"},
		{"for", "For"},
		// diacritics fold to ASCII
		{"café", "Cafe"},
		{"naïve", "Naive"},
		{"Straße", "Strasse"},
		{"Ölfarbe", "Olfarbe"},
	}
	for _, c := range cases {
		got, ok := Normalize(c.label)
		if !ok || got != c.want {
			t.Errorf("Normalize(%q) = (%q, %v), want (%q, true)", c.label, got, ok, c.want)
		}
	}
}

// TestNormalizeFailsClosedOnUnrepresentableLetters: a label containing a letter
// the Latin-1 fold table cannot represent must fail closed, not drop the letter
// and mint a plausible-but-wrong symbol from the survivors (ADR-001 D14). These
// are the common case — one diacritic in an otherwise-ASCII word — not exotic.
func TestNormalizeFailsClosedOnUnrepresentableLetters(t *testing.T) {
	for _, label := range []string{
		"żółć", "Łódź", "čeština", "Ürün adı", "Đoàn", "π value", "µservice",
	} {
		if got, ok := Normalize(label); ok {
			t.Errorf("Normalize(%q) = (%q, true), want fail-closed (\"\", false)", label, got)
		}
	}
	// Latin-1 diacritics still fold and succeed — the guard fires on dropped
	// letters, not on letters the table handles.
	for _, c := range []struct{ label, want string }{
		{"Kraków", "Krakow"},
		{"café société", "CafeSociete"},
		{"Straße", "Strasse"},
	} {
		if got, ok := Normalize(c.label); !ok || got != c.want {
			t.Errorf("Normalize(%q) = (%q, %v), want (%q, true)", c.label, got, ok, c.want)
		}
	}
}

// TestNormalizeDegenerate: a label with no usable alphanumeric content yields
// (\"\", false) so the caller (minting) supplies a fallback rather than being
// handed an empty or invalid identifier.
func TestNormalizeDegenerate(t *testing.T) {
	for _, label := range []string{"", "   ", "!!!", "___", "-", ".", "—", "😀", "→", "\t\n"} {
		if got, ok := Normalize(label); ok {
			t.Errorf("Normalize(%q) = (%q, true), want (\"\", false)", label, got)
		}
	}
}

// TestNormalizeAlwaysValidWhenOK is the load-bearing invariant behind §5's
// pipeline: whatever Normalize accepts, it returns a legal exported Go
// identifier — including the ugly inputs (glued leading digits, mixed
// punctuation, stray unicode) that the exact-match table does not enumerate.
func TestNormalizeAlwaysValidWhenOK(t *testing.T) {
	labels := []string{
		"3d model", "2nd place", "42", "123abc", "v2 payload",
		"the “quoted” thing", "a—b—c", "µservice name", "ID", "id",
		"snake_case_and-kebab mixed", "TrailingDigits99", "8ball",
		"café société", "π value", "one two three four five",
	}
	for _, label := range labels {
		got, ok := Normalize(label)
		if !ok {
			continue // degenerate is allowed; this test only constrains the ok case
		}
		if !IsExportedGoIdent(got) {
			t.Errorf("Normalize(%q) = %q, which is not a valid exported Go identifier", label, got)
		}
	}
}

// TestNormalizeIsDeterministic: the same label must always produce the same
// identifier — a code symbol is a frozen ABI and cannot shift between runs.
func TestNormalizeIsDeterministic(t *testing.T) {
	for _, label := range []string{"contact email", "2 factor enabled", "café", "3d model", ""} {
		first, ok1 := Normalize(label)
		for i := 0; i < 5; i++ {
			got, ok := Normalize(label)
			if got != first || ok != ok1 {
				t.Errorf("Normalize(%q) not deterministic: got (%q,%v) then (%q,%v)", label, first, ok1, got, ok)
			}
		}
	}
}

// TestNormalizeDoesNotConsultReservedTable documents the boundary in §5:
// normalization produces a candidate; ledger and reserved-name checks are a
// later, separate stage (#17/#18). "created at" normalizes to the reserved
// symbol CreatedAt rather than being rejected or altered here.
func TestNormalizeDoesNotConsultReservedTable(t *testing.T) {
	got, ok := Normalize("created at")
	if !ok || got != "CreatedAt" {
		t.Fatalf("Normalize(%q) = (%q,%v), want (\"CreatedAt\", true)", "created at", got, ok)
	}
	if !IsReservedCodeName(got) {
		t.Fatal("precondition: CreatedAt should be reserved, so this test proves Normalize ignores the reserved set")
	}
}

// TestNormalizeCanonicallyEquivalentLabels: a label and its NFD decomposition
// (common in text pasted from macOS) look identical, so they must mint the same
// symbol, and a decomposed letter outside the fold table must still fail
// closed. A combining mark is not a letter, so without composing first it was
// read as a word separator (NFD "Resume" with accents -> ReSume) and hid the
// letter it modified from the fail-closed guard (NFD "Sifra" with a caron ->
// SIfra). The labels are written as escapes so an editor cannot silently
// normalize them.
func TestNormalizeCanonicallyEquivalentLabels(t *testing.T) {
	for _, c := range []struct{ nfc, nfd, want string }{
		{"R\u00e9sum\u00e9", "Re\u0301sume\u0301", "Resume"},
		{"Cr\u00e8me br\u00fbl\u00e9e", "Cre\u0300me bru\u0302le\u0301e", "CremeBrulee"},
		{"Stra\u00dfe \u00c4rger", "Stra\u00dfe A\u0308rger", "StrasseArger"},
		{"na\u00efve", "nai\u0308ve", "Naive"},
	} {
		for _, label := range []string{c.nfc, c.nfd} {
			if got, ok := Normalize(label); !ok || got != c.want {
				t.Errorf("Normalize(%+q) = (%q, %v), want (%q, true)", label, got, ok, c.want)
			}
		}
	}
	for _, label := range []string{
		"S\u030cifra",        // composes to S-caron, outside the fold table
		"c\u030ce\u0161tina", // part decomposed, part precomposed
		"q\u0303uery",        // q + tilde has no precomposed form; the mark still modifies q
		"e\u0328\u0301vent",  // composes to e-ogonek; the acute stays a loose mark
	} {
		if got, ok := Normalize(label); ok {
			t.Errorf("Normalize(%+q) = (%q, true), want fail-closed (\"\", false)", label, got)
		}
	}
}

// TestNormalizeMarkNotAfterLetterSeparates pins the other side of the
// combining-mark rule. Only a mark that follows a letter fails closed; a mark
// that follows anything else decorates a symbol, not a letter, and stays a word
// separator. An emoji typed on a phone keyboard carries a variation selector
// (U+FE0F), and a keycap carries one and an enclosing keycap (U+20E3), so
// failing closed on every mark would freeze those labels as the kind fallback.
// The NFC-stable singleton (ANGSTROM SIGN) composes to the Latin-1 letter the
// fold table knows. The labels are written as escapes so an editor cannot
// silently normalize them.
func TestNormalizeMarkNotAfterLetterSeparates(t *testing.T) {
	for _, c := range []struct{ label, want string }{
		{"Rating \u2b50\ufe0f", "Rating"},   // emoji + VS16 after a word
		{"\u2b50\ufe0f Rating", "Rating"},   // emoji + VS16 before a word
		{"1\ufe0f\u20e3 count", "OneCount"}, // keycap: digit + VS16 + enclosing keycap
		{"\u0301resume", "Resume"},          // leading combining mark
		{"2\u0301 factor", "TwoFactor"},     // mark after a digit
		{"total \u0301 due", "TotalDue"},    // mark after a space
		{"\u212bngstr\u00f6m", "Angstrom"},  // NFC singleton: ANGSTROM SIGN composes to A-ring
	} {
		if got, ok := Normalize(c.label); !ok || got != c.want {
			t.Errorf("Normalize(%+q) = (%q, %v), want (%q, true)", c.label, got, ok, c.want)
		}
	}
}

// TestCanonicalLabel: the shared label canonicalizer composes to NFC, so every
// fold that calls it sees one spelling of canonically equivalent labels, and an
// already-composed label passes through unchanged.
func TestCanonicalLabel(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"Re\u0301sume\u0301s", "R\u00e9sum\u00e9s"},
		{"R\u00e9sum\u00e9s", "R\u00e9sum\u00e9s"},
		{"\u212bngstr\u00f6m", "\u00c5ngstr\u00f6m"},
		{"q\u0303uery", "q\u0303uery"},
		{"Order", "Order"},
	} {
		if got := CanonicalLabel(c.in); got != c.want {
			t.Errorf("CanonicalLabel(%+q) = %+q, want %+q", c.in, got, c.want)
		}
	}
}
