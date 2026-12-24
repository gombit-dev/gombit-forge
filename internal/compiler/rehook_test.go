package compiler

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/gombit-dev/gombit-forge/internal/compiler/gen"
	"github.com/gombit-dev/gombit-forge/internal/spec"
)

const customerExtension = "internal/extensions/customer/"

// staleHooks is what a customer hooks.go looks like once its before_create hook
// was removed from the spec: the user dropped the contract assertion, and Forge
// leaves the file alone.
const staleHooks = `package customer

import (
	"context"

	generated "` + testModule + `/internal/forge_generated/customer"
)

type Hooks struct{}

func (Hooks) BeforeCreate(ctx context.Context, draft *generated.CustomerCreateDraft) error {
	return nil
}
`

// withHook returns a copy of s with event enabled on the i'th resource.
func withHook(t *testing.T, s *spec.ProjectSpec, i int, event spec.HookEvent) *spec.ProjectSpec {
	t.Helper()
	cand := cloneSpec(t, s)
	cand.Resources[i].Hooks = append(cand.Resources[i].Hooks,
		&spec.Hook{ID: spec.MustNewID(spec.KindHook), Event: event})
	if d := spec.Validate(cand); d != nil {
		t.Fatalf("candidate invalid:\n%s", d.Error())
	}
	return cand
}

// TestValidateFirstHook: a resource's first hook is compatible only if no code
// already implements its contract. Hooks removed from the spec stay in the
// user's package, and they may not satisfy the new contract (#264, §40).
func TestValidateFirstHook(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		class gen.Class
	}{
		{"no extension package", nil, gen.ClassAdditive},
		{"package without Hooks", map[string]string{"names.go": "package customer\n\nfunc Name() string { return \"\" }\n"}, gen.ClassAdditive},
		{"Hooks only in a test", map[string]string{"names_test.go": "package customer\n\ntype Hooks struct{}\n"}, gen.ClassAdditive},
		{"stub of an earlier hook", map[string]string{"hooks.go": staleHooks}, gen.ClassBreaking},
		{"Hooks moved to another file", map[string]string{"lifecycle.go": staleHooks}, gen.ClassBreaking},
		// WriteStubs never replaces hooks.go, so nothing would declare Hooks.
		{"hooks.go without Hooks", map[string]string{"hooks.go": "package customer\n"}, gen.ClassBreaking},
		{"file that doesn't parse", map[string]string{"draft.go": "package customer\n\ntype Ho"}, gen.ClassBreaking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := sampleSpec(t)
			cand := withHook(t, base, 0, spec.HookAfterCreate)
			ws := t.TempDir()
			for name, content := range tc.files {
				writeFile(t, ws, customerExtension+name, content)
			}

			tool := &fakeToolchain{available: true, typecheckErr: errors.New("missing method AfterCreate"), t: t}
			got, err := ValidateCandidate(context.Background(), CandidateRequest{
				Workspace: ws, Module: testModule, Current: base, Candidate: cand,
			}, tool)
			if err != nil {
				t.Fatalf("ValidateCandidate: %v", err)
			}
			want, typechecks := OutcomeAccepted, 0
			if tc.class == gen.ClassBreaking {
				want, typechecks = OutcomeRejected, 1
			}
			if got.Outcome != want || got.Transition.Class != tc.class || tool.typecheckCalls != typechecks {
				t.Errorf("got %s/%s after %d typechecks, want %s/%s after %d (reasons %v)", got.Outcome,
					got.Transition.Class, tool.typecheckCalls, want, tc.class, typechecks, got.Transition.Reasons)
			}

			health, err := Evaluate(context.Background(), HealthRequest{Current: base, Candidate: cand, Workspace: ws}, nil)
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if health.ABI.Class != tc.class {
				t.Errorf("health reports %s, want %s", health.ABI.Class, tc.class)
			}
		})
	}
}

// TestValidateFirstHookOnNewResource: a new resource can come with a hook, and
// land on a package the project already has.
func TestValidateFirstHookOnNewResource(t *testing.T) {
	cand := withHook(t, sampleSpec(t), 1, spec.HookAfterCreate)
	base := cloneSpec(t, cand)
	base.Resources = base.Resources[:1]
	ws := t.TempDir()
	writeFile(t, ws, "internal/extensions/invoice/hooks.go", "package invoice\n\ntype Hooks struct{}\n")

	got, err := ValidateCandidate(context.Background(), CandidateRequest{
		Workspace: ws, Module: testModule, Current: base, Candidate: cand,
	}, &fakeToolchain{available: true, typecheckErr: errors.New("missing method AfterCreate"), t: t})
	if err != nil {
		t.Fatalf("ValidateCandidate: %v", err)
	}
	if got.Outcome != OutcomeRejected {
		t.Errorf("got %s (%s), want rejected", got.Outcome, got.Transition.Class)
	}
}

// TestValidateFirstHookNeedsWorkspace: without the project there is no telling
// whether an implementation exists, so nothing is accepted on a guess.
func TestValidateFirstHookNeedsWorkspace(t *testing.T) {
	base := sampleSpec(t)
	cand := withHook(t, base, 0, spec.HookAfterCreate)
	tool := &fakeToolchain{available: true, t: t}
	if got, err := ValidateCandidate(context.Background(), CandidateRequest{
		Module: testModule, Current: base, Candidate: cand,
	}, tool); err == nil {
		t.Errorf("ValidateCandidate = %s, want an error naming the missing workspace", got.Outcome)
	}
	health, err := Evaluate(context.Background(), HealthRequest{Current: base, Candidate: cand}, nil)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if health.ABI.Status != StatusUnknown {
		t.Errorf("ABI = %s without a workspace, want unknown", health.ABI.Status)
	}
}

// TestCandidateWorkspaceHasNewStubs: the typecheck sees the stub a first hook
// gets, and never a second Hooks beside the user's.
func TestCandidateWorkspaceHasNewStubs(t *testing.T) {
	base := sampleSpec(t)
	cand := withHook(t, withHook(t, base, 0, spec.HookAfterCreate), 1, spec.HookAfterCreate)
	ws := t.TempDir()
	writeFile(t, ws, customerExtension+"lifecycle.go", staleHooks)

	tool := &fakeToolchain{available: true, t: t, inspect: func(t *testing.T, dir string) {
		if !exists(filepath.Join(dir, "internal/extensions/invoice/hooks.go")) {
			t.Error("the invoice's new stub is missing")
		}
		if exists(filepath.Join(dir, customerExtension+"hooks.go")) {
			t.Error("a stub was added beside the customer's own Hooks")
		}
	}}
	got, err := ValidateCandidate(context.Background(), CandidateRequest{
		Workspace: ws, Module: testModule, Current: base, Candidate: cand,
	}, tool)
	if err != nil {
		t.Fatalf("ValidateCandidate: %v", err)
	}
	if got.Outcome != OutcomeAccepted || tool.typecheckCalls != 1 {
		t.Errorf("got %s after %d typechecks, want accepted after 1", got.Outcome, tool.typecheckCalls)
	}
	if exists(filepath.Join(ws, "internal/extensions/invoice")) {
		t.Error("validation wrote a stub into the caller's workspace")
	}
}
