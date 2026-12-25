package compiler

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gombit-dev/gombit-forge/internal/gombit"
	"github.com/gombit-dev/gombit-forge/internal/toolchaintest"
)

// TestExportBuildsAndRunsOutsideForge is the M7 export guarantee (DESIGN.md §28,
// §32; P2/P5, D10/D11): a project exported from Forge is an ordinary Gombit
// repository that builds and runs on its own, with no Forge runtime dependency.
//
// It compiles the sample spec, with a lifecycle hook, into a scaffolded app,
// writes the export's README and forge.json, then runs Export and extracts the
// archive into a fresh directory outside the Forge module. From that extracted
// tree alone it asserts no gombit-forge reference survives, builds the server,
// applies the migration on a throwaway Postgres, boots it and confirms it serves
// — proving the exported artifact (not just the in-place materialized tree, which
// TestM0EndToEnd covers) stands on its own.
//
// Like the M0 gate it drives the real toolchain and Postgres, so it needs
// gombit, atlas, go and docker and skips in -short or when any is absent.
func TestExportBuildsAndRunsOutsideForge(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping export end-to-end harness in -short")
	}
	toolchaintest.RequireBinaries(t, gombit.DefaultBinary, "atlas", "go", "docker")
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
	s := hookedSpec(t) // its wiring needs the extension stub (#263)

	// --- assemble the full application source over the real toolchain --------
	// BuildApplicationSource is the production Revision → ApplicationSource path:
	// scaffold + Compile/Materialize + hook stubs + composition root +
	// README/forge.json + tidy + migration, returned as the shared sanitized
	// SourceFile collection.
	sources, err := BuildApplicationSource(ctx, GombitToolchain{CLI: cli}, ApplicationSourceRequest{
		Spec: s, Module: module,
		Provenance: NewProvenance(version.String(), "e2e-revision"),
	})
	if err != nil {
		t.Fatalf("build application source: %v", err)
	}

	// --- export (ZIP the collection), then extract into a fresh tree ---------
	var archive bytes.Buffer
	if err := WriteZip(sources, &archive); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	exportDir := filepath.Join(t.TempDir(), "exported")
	extractZip(t, archive.Bytes(), exportDir)

	// The export carries its README, provenance and migration, and none of the
	// excluded metadata.
	for _, want := range []string{
		"README.md", "forge.json", "go.mod", "cmd/server/main.go", "internal/extensions/customer/hooks.go",
	} {
		if _, err := os.Stat(filepath.Join(exportDir, want)); err != nil {
			t.Errorf("export missing %s: %v", want, err)
		}
	}
	if _, err := os.Stat(filepath.Join(exportDir, ".git")); !os.IsNotExist(err) {
		t.Error("export must not carry .git")
	}
	// The app is named after the project, not the directory it was built in (#266).
	for file, want := range map[string]string{
		"gombit.yaml":         "name: acme\n",
		".env.example":        "GOMBIT_APP_NAME=acme\n",
		"frontend/index.html": "<title>acme</title>",
	} {
		content, err := os.ReadFile(filepath.Join(exportDir, filepath.FromSlash(file)))
		if err != nil || !strings.Contains(string(content), want) {
			t.Errorf("%s lacks %q (%v):\n%s", file, want, err, content)
		}
	}
	// The core guarantee: nothing in the extracted tree references Forge.
	assertNoForgeDependency(t, exportDir)

	// --- build + run the extracted app on its own ---------------------------
	pg := startPostgres(t, ctx)
	defer pg.stop()

	// Configure it as its README says: .env from the template, with these two
	// values set and nothing else (#267).
	writeDotEnv(t, exportDir, map[string]string{
		"GOMBIT_DATABASE_DSN": pg.dsn,
		"GOMBIT_JWT_SECRET":   "forge-export-e2e-secret-please-change-1",
	})
	// Only for this test's client, which won't send a Secure cookie over plain
	// HTTP as a browser does to localhost.
	env := []string{"GOMBIT_COOKIE_SECURE=false"}
	// Migrate, build and boot entirely from the extracted directory.
	runCmd(t, ctx, exportDir, env, gombit.DefaultBinary, "db", "migrate")
	// The exported app's gombit tooling sees one consistent schema chain,
	// its AutoMigrate list included (ApplyPlatformModels).
	runCmd(t, ctx, exportDir, env, gombit.DefaultBinary, "db", "check")

	bin := filepath.Join(exportDir, "server")
	runCmd(t, ctx, exportDir, nil, "go", "build", "-o", bin, "./cmd/server")

	port := freePort(t)
	appEnv := append(env, "GOMBIT_HTTP_ADDR=127.0.0.1:"+port)
	server := startServer(t, ctx, exportDir, bin, appEnv)
	defer server.stop()

	base := "http://127.0.0.1:" + port
	waitForHTTP(t, base+"/livez")

	// It serves the generated API — the exported app runs, standalone.
	runCmd(t, ctx, exportDir, appEnv, gombit.DefaultBinary, "createsuperuser",
		"--no-input", "--email", superuserEmail, "--password", superuserPassword)
	session := login(t, base)
	customerID := session.create(t, base+"/api/v1/customers", map[string]any{
		"email":  "export@example.test",
		"active": true,
	})
	got := session.get(t, base+"/api/v1/customers/"+customerID)
	if got["email"] != "export@example.test" {
		t.Errorf("read-back customer email = %v, want export@example.test", got["email"])
	}

	t.Logf("export gate cleared: exported app built and served from %s (customer %s)", exportDir, customerID)
}

// writeDotEnv creates dir's .env from its .env.example, replacing the given
// variables, each of which the template must set.
func writeDotEnv(t *testing.T, dir string, values map[string]string) {
	t.Helper()
	template, err := os.ReadFile(filepath.Join(dir, ".env.example"))
	if err != nil {
		t.Fatalf("the export has no .env template: %v", err)
	}
	lines := strings.Split(string(template), "\n")
	for name, value := range values {
		i := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, name+"=") })
		if i < 0 {
			t.Fatalf(".env.example doesn't set %s", name)
		}
		lines[i] = name + `="` + value + `"`
	}
	writeAppFile(t, dir, ".env", []byte(strings.Join(lines, "\n")))
}

// extractZip writes the archive's entries under dest, creating parent dirs and
// preserving each entry's mode. It rejects any entry whose path escapes dest
// (zip-slip), so a malformed archive can't write outside the destination.
func extractZip(t *testing.T, data []byte, dest string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	for _, f := range zr.File {
		target := filepath.Join(dest, f.Name)
		rel, err := filepath.Rel(dest, target)
		if err != nil || rel == ".." || filepath.IsAbs(rel) || hasDotDotPrefix(rel) {
			t.Fatalf("archive entry %q escapes destination", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", f.Name, err)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open entry %s: %v", f.Name, err)
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, f.Mode())
		if err != nil {
			rc.Close()
			t.Fatalf("create %s: %v", target, err)
		}
		if _, err := io.Copy(out, rc); err != nil {
			rc.Close()
			out.Close()
			t.Fatalf("write %s: %v", target, err)
		}
		rc.Close()
		out.Close()
	}
}

func hasDotDotPrefix(rel string) bool {
	return len(rel) >= 3 && rel[0] == '.' && rel[1] == '.' && (rel[2] == filepath.Separator)
}
