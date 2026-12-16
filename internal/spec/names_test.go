package spec

import (
	"go/token"
	"strings"
	"testing"
)

// reservedResourceFolds is every package fold a resource may not take: each Go
// keyword (enumerated from go/token, not from goKeywords, so a keyword missing
// there fails here) plus the go-tool directory names and the generator's
// extension directory.
func reservedResourceFolds() []string {
	folds := []string{"main", "documentation", "internal", "testdata", "extension"}
	for tok := token.Token(0); tok < 256; tok++ {
		if tok.IsKeyword() {
			folds = append(folds, tok.String())
		}
	}
	return folds
}

// TestReservedResourceCodeNameRejectsEveryReservedFold is the under-reject
// side: every reserved fold is caught in each casing a code symbol can spell it
// in, since the fold lowercases.
func TestReservedResourceCodeNameRejectsEveryReservedFold(t *testing.T) {
	folds := reservedResourceFolds()
	if len(folds) != 5+25 {
		t.Fatalf("go/token lists %d keywords, want 25", len(folds)-5)
	}
	for _, fold := range folds {
		for _, code := range []string{strings.ToUpper(fold[:1]) + fold[1:], strings.ToUpper(fold)} {
			reason, reserved := ReservedResourceCodeName(code)
			if !reserved || reason == "" {
				t.Errorf("ReservedResourceCodeName(%q) = (%q, %v), want reserved with a reason", code, reason, reserved)
			}
		}
	}
	if _, reserved := ReservedResourceCodeName("TestData"); !reserved {
		t.Error("TestData folds to testdata and must be reserved")
	}
}

// TestReservedResourceCodeNameAcceptsNearMisses is the over-reject side. A
// resource's package is imported under an alias everywhere outside it, so a
// fold that is a predeclared identifier, a builtin or init builds; so does a
// name that only starts or ends like a reserved one. None of these may be
// reserved: each builds on main, and a frozen symbol cannot be renamed.
func TestReservedResourceCodeNameAcceptsNearMisses(t *testing.T) {
	for _, code := range []string{
		// Predeclared identifiers and builtins.
		"Error", "Nil", "Any", "String", "True", "False", "Iota", "Len", "Cap",
		"Make", "New", "Copy", "Append", "Delete", "Close", "Print", "Panic",
		"Recover", "Complex", "Real", "Max", "Min", "Clear",
		// init cannot be an import name, but is imported only under an alias.
		"Init",
		// Identifiers the importing files use: AutoMigrate's db, RegisterAll's app.
		"Db", "App",
		// Prefixes and extensions of reserved folds.
		"Errors", "Initial", "Extensions", "Extension2", "Nils", "Mains",
		"Internals", "Types", "Typed", "Documentations", "TestDatas", "Vendor",
	} {
		if reason, reserved := ReservedResourceCodeName(code); reserved {
			t.Errorf("ReservedResourceCodeName(%q) reserved it (%s); it must stay legal", code, reason)
		}
	}
}

// TestMintSkipsReservedResourcePackage: the resource allocator never hands out
// a symbol whose package the generated app cannot use, and leaves every other
// symbol as the label minted it.
func TestMintSkipsReservedResourcePackage(t *testing.T) {
	l := NewLedger()
	for label, want := range map[string]string{
		"Extension": "Extension2",
		"Type":      "Type2",
		"Main":      "Main2",
		"Error":     "Error",
		"Make":      "Make",
		"Init":      "Init",
	} {
		got, err := Mint(l, NamespaceResource, label, ID("res_"+label), IsReservedResourceCodeName)
		if err != nil {
			t.Fatalf("Mint(%q): %v", label, err)
		}
		if got != want {
			t.Errorf("Mint(%q) = %q, want %q", label, got, want)
		}
	}
}
