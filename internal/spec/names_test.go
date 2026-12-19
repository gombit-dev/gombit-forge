package spec

import "testing"

func TestIsSafeDefaultValueRejectsEdgeApostrophes(t *testing.T) {
	// GORM trims every leading and trailing apostrophe from the tag value
	// (gorm.io/gorm/schema/field.go:265-266), so these would lose the edge
	// apostrophe and store a different value.
	for _, value := range []string{"'tis", "students'", "'", "''", "'a'"} {
		t.Run(value, func(t *testing.T) {
			if ok, bad := IsSafeDefaultValue(value); ok {
				t.Fatalf("IsSafeDefaultValue(%q) = true, want false", value)
			} else if bad != "'" {
				t.Errorf("IsSafeDefaultValue(%q) bad = %q, want %q", value, bad, "'")
			}
		})
	}
}

func TestIsSafeDefaultValueKeepsInteriorApostrophes(t *testing.T) {
	for _, value := range []string{"it's", "O'Brien", "a''b", "Rock 'n' roll (live)"} {
		t.Run(value, func(t *testing.T) {
			if ok, bad := IsSafeDefaultValue(value); !ok {
				t.Fatalf("IsSafeDefaultValue(%q) = false (%q), want true", value, bad)
			}
		})
	}
}
