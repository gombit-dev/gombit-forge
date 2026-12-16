package compiler

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gombit-dev/gombit-forge/internal/gombit"
	"github.com/gombit-dev/gombit-forge/internal/spec"
	"github.com/gombit-dev/gombit-forge/internal/toolchaintest"
)

// TestResourcePackageNamesBuild is the acceptance check for #289 and #265: a
// resource's package is imported into register.go and the scaffold's
// internal/platform/database.go, and the name those files bind it to must not
// shadow anything they use.
//
// Each resource here folds to a name that broke the build while the import
// was bare: error and nil (both files return them), init (not importable under
// its own name) and db (AutoMigrate's parameter, #265). Make is a builtin that
// built either way and must keep building. Error declares a hook, so
// register.go also imports its extension package.
//
// It scaffolds a real Gombit app and runs go build, so it needs gombit and go,
// and skips in -short or when either is absent. CI's toolchain lane runs it.
func TestResourcePackageNamesBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping gombit-app build test in -short")
	}
	toolchaintest.RequireBinaries(t, gombit.DefaultBinary, "go")
	cli := &gombit.CLI{}
	version, err := cli.Version(context.Background())
	if err != nil {
		t.Fatalf("gombit version: %v", err)
	}
	if err := gombit.CheckSupported(version); err != nil {
		toolchaintest.Skipf(t, "installed toolchain unsupported: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	const module = "example.com/app"
	dir := filepath.Join(t.TempDir(), "app")
	if err := cli.Scaffold(ctx, gombit.ScaffoldRequest{
		Dir: dir, Name: "app", Module: module,
		Database: gombit.DatabasePostgres, Auth: gombit.AuthCookie, UI: gombit.UIMinimal,
		Tidy: true,
	}); err != nil {
		t.Fatalf("scaffold: %v", err)
	}

	s := namedResourcesSpec(t, "Error", "Nil", "Init", "Db", "Make")
	s.Resources[0].Hooks = []*spec.Hook{{ID: spec.MustNewID(spec.KindHook), Event: spec.HookBeforeCreate}}
	if d := spec.Validate(s); d != nil {
		t.Fatalf("spec invalid:\n%s", d.Error())
	}

	files, err := Compile(s, module)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	stubs, err := StubFiles(s, module)
	if err != nil {
		t.Fatalf("stubs: %v", err)
	}
	for _, f := range append(files, stubs...) {
		writeAppFile(t, dir, f.Path, f.Content)
	}
	writeAppFile(t, dir, CompositionRootPath, mustCompositionRoot(t, module))
	models, err := MigrationModelsForSpec(s, module)
	if err != nil {
		t.Fatalf("migration models: %v", err)
	}
	if err := ApplyPlatformModels(dir, models); err != nil {
		t.Fatalf("platform models: %v", err)
	}

	runCmd(t, ctx, dir, nil, "go", "mod", "tidy")
	runCmd(t, ctx, dir, nil, "go", "build", "./...")
}

// namedResourcesSpec is a project with one admin-visible, fully enabled
// resource per code name, each with a single string field.
func namedResourcesSpec(t *testing.T, codeNames ...string) *spec.ProjectSpec {
	t.Helper()
	s := &spec.ProjectSpec{
		SpecVersion: spec.SpecVersion,
		Project:     spec.Project{ID: spec.MustNewID(spec.KindProject), Name: "Acme", Slug: "acme"},
		Database:    spec.Database{Driver: spec.DriverPostgres},
		Auth:        spec.Auth{Mode: spec.AuthCookie},
	}
	for _, code := range codeNames {
		s.Resources = append(s.Resources, &spec.Resource{
			ID: spec.MustNewID(spec.KindResource), Label: code, LabelPlural: code + "s",
			CodeName: code, StorageName: strings.ToLower(code) + "s",
			Behavior: spec.ResourceBehavior{
				CreateEnabled: true, UpdateEnabled: true, DeleteEnabled: true, AdminVisible: true,
			},
			Fields: []*spec.Field{
				{ID: spec.MustNewID(spec.KindField), Label: "Name", Type: spec.TypeString, CodeName: "Name", StorageName: "name"},
			},
		})
	}
	if d := spec.Validate(s); d != nil {
		t.Fatalf("spec invalid:\n%s", d.Error())
	}
	return s
}
