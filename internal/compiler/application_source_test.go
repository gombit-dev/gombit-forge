package compiler

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gombit-dev/gombit-forge/internal/gombit"
	"github.com/gombit-dev/gombit-forge/internal/spec"
)

// fakeSourceToolchain stands in for the real Gombit toolchain: Scaffold lays down a
// minimal canonical base tree (including an .env secret, to prove sanitization),
// and Tidy/MakeMigrations record that the assembly drove them.
type fakeSourceToolchain struct {
	scaffold                     gombit.ScaffoldRequest
	scaffolded, tidied, migrated bool
	tidiedWith                   []string // extension files present at Tidy
}

func (f *fakeSourceToolchain) Scaffold(_ context.Context, req gombit.ScaffoldRequest) error {
	f.scaffolded = true
	f.scaffold = req
	base := map[string]string{
		"go.mod":                    "module " + req.Module + "\n",
		"cmd/server/main.go":        "package main // scaffold placeholder — overwritten by the composition root\n",
		"internal/web/static/.keep": "",
		".env":                      "GOMBIT_JWT_SECRET=scaffold-secret\n",
		PlatformDatabasePath:        scaffoldPlatformDatabase,
	}
	for path, content := range base {
		if err := writeRootFile(req.Dir, path, []byte(content)); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeSourceToolchain) Tidy(_ context.Context, dir string) error {
	f.tidied = true
	stubs, err := fs.Glob(os.DirFS(dir), "internal/extensions/*/*.go")
	f.tidiedWith = stubs
	return err
}

func (f *fakeSourceToolchain) MakeMigrations(_ context.Context, req gombit.MakeMigrationsRequest) error {
	f.migrated = true
	return writeRootFile(req.Dir, "database/migrations/0001_initial.sql", []byte("-- initial migration\n"))
}

func TestBuildApplicationSource(t *testing.T) {
	fake := &fakeSourceToolchain{}
	files, err := BuildApplicationSource(context.Background(), fake, ApplicationSourceRequest{
		Spec:       sampleSpec(t),
		Module:     "example.com/app",
		Provenance: NewProvenance("v0.1.7", "rev_1"),
	})
	if err != nil {
		t.Fatalf("build application source: %v", err)
	}
	if !fake.scaffolded || !fake.tidied || !fake.migrated {
		t.Errorf("assembly must drive the toolchain seam: scaffold=%v tidy=%v migrate=%v",
			fake.scaffolded, fake.tidied, fake.migrated)
	}

	byPath := map[string]SourceFile{}
	for _, f := range files {
		byPath[f.Path] = f
	}
	// The assembled collection composes every piece.
	for _, want := range []string{
		"go.mod",                    // scaffold base
		"internal/web/static/.keep", // scaffold base
		"internal/forge_generated/customer/model.go", // Compile + Materialize
		"cmd/server/main.go",                         // composition root
		"README.md",                                  // #82
		"forge.json",                                 // #83
		"database/migrations/0001_initial.sql",       // toolchain migration
	} {
		if _, ok := byPath[want]; !ok {
			t.Errorf("assembled source missing %s", want)
		}
	}
	// The composition root overwrote the scaffold placeholder with the real main.
	if root := string(byPath["cmd/server/main.go"].Content); !strings.Contains(root, "forge.RegisterAll(app)") {
		t.Errorf("composition root not written over the scaffold placeholder:\n%s", root)
	}
	// The scaffold's AutoMigrate list names the generated models.
	if db := string(byPath[PlatformDatabasePath].Content); !strings.Contains(db, "&forgecustomer.Customer{},\n\t\t&forgeinvoice.Invoice{},") {
		t.Errorf("generated models not added to the scaffold's AutoMigrate:\n%s", db)
	}
	// Sanitization still applies to the assembled tree: the scaffold's .env secret
	// is not shipped.
	if _, ok := byPath[".env"]; ok {
		t.Error("assembled source must not ship the scaffold's .env secret")
	}
}

// TestBuildApplicationSourceWritesHookStubs: the generated wiring of a resource
// with hooks imports its extension package, so without the stub the tree doesn't
// build (#263).
func TestBuildApplicationSourceWritesHookStubs(t *testing.T) {
	const stub = "internal/extensions/customer/hooks.go"
	s := hookedSpec(t)
	fake := &fakeSourceToolchain{}
	files, err := BuildApplicationSource(context.Background(), fake, ApplicationSourceRequest{
		Spec: s, Module: "example.com/app", Provenance: NewProvenance("v0.1.7", "rev_1"),
	})
	if err != nil {
		t.Fatalf("build application source: %v", err)
	}
	want, err := StubFiles(s, "example.com/app")
	if err != nil {
		t.Fatalf("StubFiles: %v", err)
	}
	var got []byte
	for _, f := range files {
		if f.Path == stub {
			got = f.Content
		}
	}
	if !bytes.Equal(got, want[0].Content) {
		t.Errorf("%s = %q, want the generated stub", stub, got)
	}
	// go mod tidy is the first step that needs the package to exist.
	if !slices.Contains(fake.tidiedWith, stub) {
		t.Errorf("%s was not there when the modules were tidied", stub)
	}
}

// TestBuildApplicationSourceNamesTheApp: gombit new names the application after
// the directory it creates, so that directory carries the project's slug, not a
// temporary name that differs on every build (#266).
func TestBuildApplicationSourceNamesTheApp(t *testing.T) {
	s := sampleSpec(t)
	s.Project.Slug = "field-service"
	fake := &fakeSourceToolchain{}
	if _, err := BuildApplicationSource(context.Background(), fake, ApplicationSourceRequest{
		Spec: s, Module: "github.com/octocat/2024.app", Provenance: NewProvenance("v0.1.7", "rev_1"),
	}); err != nil {
		t.Fatalf("build application source: %v", err)
	}
	if dir := filepath.Base(fake.scaffold.Dir); dir != "field-service" || fake.scaffold.Name != "field-service" {
		t.Errorf("scaffolded %q in a directory named %q, want field-service for both", fake.scaffold.Name, dir)
	}
	if _, err := os.Stat(filepath.Dir(fake.scaffold.Dir)); !os.IsNotExist(err) {
		t.Errorf("the scratch workspace was left behind (%v)", err)
	}
}

// TestBuildApplicationSourceRefusesBeforeScaffolding: the slug becomes a path, so
// an invalid spec is refused before anything is written.
func TestBuildApplicationSourceRefusesBeforeScaffolding(t *testing.T) {
	s := sampleSpec(t)
	s.Project.Slug = "../escape"
	fake := &fakeSourceToolchain{}
	if _, err := BuildApplicationSource(context.Background(), fake, ApplicationSourceRequest{
		Spec: s, Module: "example.com/app",
	}); err == nil {
		t.Error("a spec with an invalid slug must error")
	}
	if fake.scaffolded {
		t.Errorf("scaffolded into %s from an invalid spec", fake.scaffold.Dir)
	}
}

func TestBuildApplicationSourceValidatesRequest(t *testing.T) {
	fake := &fakeSourceToolchain{}
	if _, err := BuildApplicationSource(context.Background(), fake, ApplicationSourceRequest{Module: "example.com/app"}); err == nil {
		t.Error("a nil spec must error")
	}
	if _, err := BuildApplicationSource(context.Background(), fake, ApplicationSourceRequest{Spec: sampleSpec(t)}); err == nil {
		t.Error("an empty module must error")
	}
}

func TestBuildApplicationSourceRepairsLegacyDuplicateFieldRefs(t *testing.T) {
	base := sampleSpecWithTable(t)
	emailID := base.Resources[0].Fields[0].ID
	base.Resources[0].Behavior.SortableFields = []spec.ID{emailID}
	base.Pages[0].Table.Columns = []spec.ID{emailID}

	legacy := cloneSpec(t, base)
	legacy.Resources[0].Behavior.SortableFields = []spec.ID{emailID, emailID}
	legacy.Pages[0].Table.Columns = []spec.ID{emailID, emailID}
	legacy.Pages[0].Table.Filters = append(legacy.Pages[0].Table.Filters, legacy.Pages[0].Table.Filters[0])

	if !spec.Validate(legacy).OnlyDuplicateFieldRefs() {
		t.Fatalf("legacy spec should fail only on duplicate field references: %v", spec.Validate(legacy))
	}

	prov := NewProvenance("v0.1.7", "rev_1")
	want, err := BuildApplicationSource(context.Background(), &fakeSourceToolchain{}, ApplicationSourceRequest{
		Spec:       base,
		Module:     "example.com/app",
		Provenance: prov,
	})
	if err != nil {
		t.Fatalf("build base: %v", err)
	}
	got, err := BuildApplicationSource(context.Background(), &fakeSourceToolchain{}, ApplicationSourceRequest{
		Spec:       legacy,
		Module:     "example.com/app",
		Provenance: prov,
	})
	if err != nil {
		t.Fatalf("build legacy: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("source file count: got %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Path != want[i].Path || !bytes.Equal(got[i].Content, want[i].Content) {
			t.Errorf("source file %d (%s) differs from deduplicated build", i, want[i].Path)
		}
	}

	broken := cloneSpec(t, legacy)
	broken.Resources[0].Behavior.ListFields = append(broken.Resources[0].Behavior.ListFields, "fld_missing")
	if _, err := BuildApplicationSource(context.Background(), &fakeSourceToolchain{}, ApplicationSourceRequest{
		Spec:       broken,
		Module:     "example.com/app",
		Provenance: prov,
	}); err == nil {
		t.Error("BuildApplicationSource must still refuse a spec with other validation errors")
	}
}
