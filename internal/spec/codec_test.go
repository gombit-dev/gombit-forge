package spec

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestMarshalIsDeterministic is the core reproducibility guarantee: the same
// spec must always produce the same bytes (DESIGN.md §9, ADR-001 §70).
func TestMarshalIsDeterministic(t *testing.T) {
	first, err := Marshal(validSpec())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// Re-marshalling a freshly built but equal spec must match byte for byte.
	for i := range 20 {
		next, err := Marshal(validSpec())
		if err != nil {
			t.Fatalf("marshal %d: %v", i, err)
		}
		if !bytes.Equal(first, next) {
			t.Fatalf("marshal %d differs from first encoding:\nfirst:\n%s\ngot:\n%s", i, first, next)
		}
	}
}

// TestEmptyAndAbsentCollectionsEncodeIdentically guards the lineage anchor:
// an absent collection and an empty one describe the same spec, so they must
// not produce different digests (ADR-001 §60).
func TestEmptyAndAbsentCollectionsEncodeIdentically(t *testing.T) {
	absent := &ProjectSpec{SpecVersion: SpecVersion}
	empty := &ProjectSpec{
		SpecVersion: SpecVersion,
		Resources:   []*Resource{},
		Pages:       []*Page{},
		Navigation:  []*NavItem{},
	}

	absentJSON := mustMarshal(t, absent)
	emptyJSON := mustMarshal(t, empty)
	if !bytes.Equal(absentJSON, emptyJSON) {
		t.Errorf("absent and empty collections encode differently:\nabsent:\n%s\nempty:\n%s",
			absentJSON, emptyJSON)
	}

	absentHash, err := Hash(absent)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	emptyHash, err := Hash(empty)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if absentHash != emptyHash {
		t.Errorf("lineage digest differs for identical specs: %s vs %s", absentHash, emptyHash)
	}

	// Collections are always emitted, never null.
	if bytes.Contains(absentJSON, []byte("null")) {
		t.Errorf("canonical encoding contains null:\n%s", absentJSON)
	}
}

// TestNestedEmptyCollectionsEncodeIdentically covers the same rule one level
// down: a resource with no fields must encode the same either way.
func TestNestedEmptyCollectionsEncodeIdentically(t *testing.T) {
	withNil := validSpec()
	withNil.Resources[0].Fields = nil

	withEmpty := validSpec()
	withEmpty.Resources[0].Fields = []*Field{}

	if !bytes.Equal(mustMarshal(t, withNil), mustMarshal(t, withEmpty)) {
		t.Error("nil and empty field slices encode differently")
	}
}

// TestEmptyAndAbsentBlocksEncodeIdentically covers the optional config blocks:
// an empty branding, table, form or dashboard block means "use the defaults",
// the same as an absent one, so the two must share a lineage digest (#299). A
// block holding only empty slices is empty too.
func TestEmptyAndAbsentBlocksEncodeIdentically(t *testing.T) {
	cases := []struct {
		name  string
		empty func(*ProjectSpec)
	}{
		{"branding", func(s *ProjectSpec) { s.Branding = &Branding{} }},
		{"table", func(s *ProjectSpec) { s.Pages[1].Table = &TableConfig{} }},
		{"table with empty slices", func(s *ProjectSpec) {
			s.Pages[1].Table = &TableConfig{Columns: []ID{}, Filters: []ID{}}
		}},
		{"form", func(s *ProjectSpec) { s.Pages[1].Form = &FormConfig{} }},
		{"form with empty slices", func(s *ProjectSpec) {
			s.Pages[1].Form = &FormConfig{Fields: []ID{}}
		}},
		{"dashboard", func(s *ProjectSpec) { s.Pages[0].Dashboard = &DashboardConfig{} }},
		{"dashboard with empty slices", func(s *ProjectSpec) {
			s.Pages[0].Dashboard = &DashboardConfig{
				CountCards:     []DashboardCard{},
				RecentLists:    []DashboardCard{},
				AggregateCards: []AggregateCard{},
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			absent := specWithoutBlocks()
			empty := specWithoutBlocks()
			tc.empty(empty)

			absentJSON := mustMarshal(t, absent)
			emptyJSON := mustMarshal(t, empty)
			if !bytes.Equal(absentJSON, emptyJSON) {
				t.Errorf("absent and empty block encode differently:\nabsent:\n%s\nempty:\n%s",
					absentJSON, emptyJSON)
			}
			absentHash, err := Hash(absent)
			if err != nil {
				t.Fatalf("hash: %v", err)
			}
			emptyHash, err := Hash(empty)
			if err != nil {
				t.Fatalf("hash: %v", err)
			}
			if absentHash != emptyHash {
				t.Errorf("lineage digest differs for identical specs: %s vs %s", absentHash, emptyHash)
			}
		})
	}
}

// TestNonEmptyBlocksStillEncode guards the other side of the rule: a block that
// sets anything, even a lone boolean or number, is not the defaults and must
// survive the encoding.
func TestNonEmptyBlocksStillEncode(t *testing.T) {
	cases := []struct {
		name string
		key  string
		set  func(*ProjectSpec)
	}{
		{"branding", `"branding"`, func(s *ProjectSpec) { s.Branding = &Branding{Appearance: "dark"} }},
		{"table search", `"table"`, func(s *ProjectSpec) { s.Pages[1].Table = &TableConfig{Search: true} }},
		{"table page size", `"table"`, func(s *ProjectSpec) { s.Pages[1].Table = &TableConfig{PageSize: 10} }},
		{"form", `"form"`, func(s *ProjectSpec) { s.Pages[1].Form = &FormConfig{Layout: "two_column"} }},
		{"dashboard", `"dashboard"`, func(s *ProjectSpec) {
			s.Pages[0].Dashboard = &DashboardConfig{CountCards: []DashboardCard{{Resource: fixCustomer}}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := specWithoutBlocks()
			tc.set(s)
			if data := mustMarshal(t, s); !bytes.Contains(data, []byte(tc.key)) {
				t.Errorf("non-empty block %s dropped from the encoding:\n%s", tc.key, data)
			}
		})
	}
}

// TestEmptyOffTypeBlockValidatesLikeAbsent pins the contract across layers: an
// empty block is the absent block for validation too, not only for the
// encoding. An empty block on a page whose type does not own it shares the
// valid spec's digest, so Validate must accept it, before and after Clone.
func TestEmptyOffTypeBlockValidatesLikeAbsent(t *testing.T) {
	cases := []struct {
		name  string
		base  func(*ProjectSpec) // shared by both specs; may be nil
		empty func(*ProjectSpec)
	}{
		{"form on a table page", nil, func(s *ProjectSpec) { s.Pages[1].Form = &FormConfig{} }},
		{"form with empty slices on a table page", nil, func(s *ProjectSpec) {
			s.Pages[1].Form = &FormConfig{Fields: []ID{}}
		}},
		{"dashboard on a table page", nil, func(s *ProjectSpec) { s.Pages[1].Dashboard = &DashboardConfig{} }},
		{"table on a dashboard page", nil, func(s *ProjectSpec) { s.Pages[0].Table = &TableConfig{} }},
		{"table on a detail page", func(s *ProjectSpec) {
			s.Pages[2].Type = PageResourceDetail
			s.Pages[2].Table = nil
		}, func(s *ProjectSpec) { s.Pages[2].Table = &TableConfig{Columns: []ID{}} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			absent := validSpec()
			empty := validSpec()
			if tc.base != nil {
				tc.base(absent)
				tc.base(empty)
			}
			tc.empty(empty)

			absentHash, err := Hash(absent)
			if err != nil {
				t.Fatalf("hash: %v", err)
			}
			emptyHash, err := Hash(empty)
			if err != nil {
				t.Fatalf("hash: %v", err)
			}
			if absentHash != emptyHash {
				t.Fatalf("empty block changed the digest: %s vs %s", emptyHash, absentHash)
			}
			if diagnostics := Validate(absent); diagnostics != nil {
				t.Fatalf("fixture without the block is invalid:\n%s", diagnostics.Error())
			}
			if diagnostics := Validate(empty); diagnostics != nil {
				t.Errorf("Validate(spec with empty block) disagrees with its digest:\n%s", diagnostics.Error())
			}
			clone, err := empty.Clone()
			if err != nil {
				t.Fatalf("clone: %v", err)
			}
			if diagnostics := Validate(clone); diagnostics != nil {
				t.Errorf("Validate(Clone()) disagrees with its digest:\n%s", diagnostics.Error())
			}
		})
	}
}

// TestUnmarshalEmptyBlockValidatesLikeAbsent drives the same contract through
// the decode path a submitted candidate takes: JSON with an empty or null block
// must decode to a spec that hashes and validates like one without it.
func TestUnmarshalEmptyBlockValidatesLikeAbsent(t *testing.T) {
	page := func(doc map[string]any, index int) map[string]any {
		return doc["pages"].([]any)[index].(map[string]any)
	}
	cases := []struct {
		name  string
		block func(doc map[string]any)
	}{
		{"branding {}", func(doc map[string]any) { doc["branding"] = map[string]any{} }},
		{"branding null", func(doc map[string]any) { doc["branding"] = nil }},
		{"form {} on a table page", func(doc map[string]any) { page(doc, 1)["form"] = map[string]any{} }},
		{"dashboard {} on a table page", func(doc map[string]any) { page(doc, 1)["dashboard"] = map[string]any{} }},
		{"table {} on a dashboard page", func(doc map[string]any) { page(doc, 0)["table"] = map[string]any{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			absent := validSpec()
			absent.Branding = nil

			var doc map[string]any
			if err := json.Unmarshal(mustMarshal(t, absent), &doc); err != nil {
				t.Fatalf("decode fixture: %v", err)
			}
			tc.block(doc)
			candidateJSON, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("encode candidate: %v", err)
			}

			candidate, err := Unmarshal(candidateJSON)
			if err != nil {
				t.Fatalf("unmarshal candidate: %v", err)
			}
			absentHash, err := Hash(absent)
			if err != nil {
				t.Fatalf("hash: %v", err)
			}
			candidateHash, err := Hash(candidate)
			if err != nil {
				t.Fatalf("hash: %v", err)
			}
			if candidateHash != absentHash {
				t.Errorf("empty block changed the digest: %s vs %s", candidateHash, absentHash)
			}
			if diagnostics := Validate(candidate); diagnostics != nil {
				t.Errorf("decoded candidate with an empty block is invalid:\n%s", diagnostics.Error())
			}
		})
	}
}

// TestCanonicalBlocksDoNotMutateInput confirms dropping an empty block happens
// on the copy, not on the caller's spec.
func TestCanonicalBlocksDoNotMutateInput(t *testing.T) {
	s := specWithoutBlocks()
	s.Branding = &Branding{}
	s.Pages[0].Dashboard = &DashboardConfig{}
	s.Pages[1].Table = &TableConfig{}

	mustMarshal(t, s)
	if s.Branding == nil || s.Pages[0].Dashboard == nil || s.Pages[1].Table == nil {
		t.Error("Marshal mutated the caller's spec")
	}
}

// specWithoutBlocks is the fixture with every optional config block removed,
// so a test can add back exactly the block it is about.
func specWithoutBlocks() *ProjectSpec {
	s := validSpec()
	s.Branding = nil
	s.Pages[0].Dashboard = nil
	s.Pages[1].Table = nil
	return s
}

// TestMarshalDoesNotMutateInput confirms canonicalization copies rather than
// rewriting the caller's spec.
func TestMarshalDoesNotMutateInput(t *testing.T) {
	s := &ProjectSpec{SpecVersion: SpecVersion}

	if _, err := Marshal(s); err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if s.Resources != nil || s.Pages != nil || s.Navigation != nil {
		t.Error("Marshal mutated the caller's spec")
	}
}

func TestRoundTripIsLossless(t *testing.T) {
	original := validSpec()

	encoded, err := Marshal(original)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	decoded, err := Unmarshal(encoded)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	reencoded, err := Marshal(decoded)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}

	if !bytes.Equal(encoded, reencoded) {
		t.Errorf("round trip changed encoding:\nbefore:\n%s\nafter:\n%s", encoded, reencoded)
	}
}

// TestRoundTripPreservesIdentityAndSymbols guards the properties ADR-001 §70
// requires serialization to preserve.
func TestRoundTripPreservesIdentityAndSymbols(t *testing.T) {
	decoded, err := Unmarshal(mustMarshal(t, validSpec()))
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	customer := decoded.FindResource(fixCustomer)
	if customer == nil {
		t.Fatal("customer resource lost in round trip")
	}
	if customer.CodeName != "Customer" || customer.StorageName != "customers" {
		t.Errorf("naming domains not preserved: code=%q storage=%q",
			customer.CodeName, customer.StorageName)
	}

	email := customer.FindField(fixCustomerEmail)
	if email == nil {
		t.Fatal("email field lost in round trip")
	}
	if email.CodeName != "Email" || email.StorageName != "email" || !email.Unique {
		t.Errorf("field attributes not preserved: %+v", email)
	}

	// Ordering is meaningful and must survive.
	wantOrder := []ID{fixCustomerName, fixCustomerEmail, fixCustomerActive, fixCustomerTier}
	if len(customer.Fields) != len(wantOrder) {
		t.Fatalf("field count changed: got %d want %d", len(customer.Fields), len(wantOrder))
	}
	for i, want := range wantOrder {
		if customer.Fields[i].ID != want {
			t.Errorf("field %d: got %s want %s", i, customer.Fields[i].ID, want)
		}
	}
}

func TestUnmarshalRejectsUnknownFields(t *testing.T) {
	// A spec written by a newer compiler must fail loudly rather than losing
	// the unknown data on the next write.
	_, err := Unmarshal([]byte(`{"spec_version":1,"surprise":true}`))
	if err == nil {
		t.Fatal("expected error for unknown field")
	}
}

func TestUnmarshalRejectsUnsupportedVersion(t *testing.T) {
	_, err := Unmarshal([]byte(`{"spec_version":99}`))
	if err == nil {
		t.Fatal("expected error for unsupported spec_version")
	}
}

func TestHashChangesWithContentAndIsStable(t *testing.T) {
	base := validSpec()

	first, err := Hash(base)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	again, err := Hash(validSpec())
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if first != again {
		t.Errorf("hash unstable across equal specs: %s vs %s", first, again)
	}

	// A relabel is a real content change and must move the hash, even though
	// it leaves the extension ABI untouched.
	changed := validSpec()
	changed.Resources[0].Label = "Client"
	other, err := Hash(changed)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if other == first {
		t.Error("hash did not change after relabel")
	}
}

// TestGoldenCanonicalJSON pins the exact on-disk encoding. Regenerate with
// -update only when the schema deliberately changes.
func TestGoldenCanonicalJSON(t *testing.T) {
	got := mustMarshal(t, validSpec())
	golden := filepath.Join("testdata", "acme_crm.json")

	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatalf("mkdir testdata: %v", err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatalf("write golden: %v", err)
		}
		t.Log("golden updated")
		return
	}

	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (run with UPDATE_GOLDEN=1 to create): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("canonical encoding drifted from golden file.\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func mustMarshal(t *testing.T, s *ProjectSpec) []byte {
	t.Helper()
	data, err := Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return data
}
