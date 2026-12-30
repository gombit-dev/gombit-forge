package compiler

import (
	"fmt"
	"sort"

	"github.com/gombit-dev/gombit-forge/internal/compiler/gen"
	"github.com/gombit-dev/gombit-forge/internal/compiler/graph"
	"github.com/gombit-dev/gombit-forge/internal/spec"
)

// Fingerprint is the extension_abi_sha256 of a spec's backend extension surface
// (ADR-001 §39): the stable digest user extension code binds to. Two specs that
// differ only in labels, storage names, page/navigation order or other
// presentation carry the same fingerprint; a source-symbol rename or an
// extension-visible type change changes it.
//
// The spec must be semantically valid — Fingerprint builds the domain graph,
// which refuses an invalid spec — so a fingerprint is only defined for a spec
// that could compile.
func Fingerprint(s *spec.ProjectSpec) (string, error) {
	abi, err := extensionABI(s)
	if err != nil {
		return "", err
	}
	return abi.Sum()
}

// ClassifyEdit classifies a candidate spec transition against the current spec
// (ADR-001 §37-41), the ABI-diff step of the candidate mutation pipeline.
//
// Both specs must already be semantically valid (the pipeline validates before
// it reaches ABI classification, §37); ClassifyEdit builds each graph and
// returns an error if either is invalid. The result says whether the candidate
// is ABI-neutral (may commit without user code compiling, §38), additive
// (compatible new surface, §40) or breaking (needs candidate compatibility
// validation before it can become current, §41).
//
// It sees only the specs, so a resource's first hook is always additive here.
// ValidateCandidate and Evaluate also look at the project's extension code.
//
// Legacy duplicate field references, edge-apostrophe defaults and incomplete
// forms are repaired on a copy of the current spec for classification, so an
// edit that fixes them is not blocked by the spec it repairs.
// The candidate must still be fully valid.
func ClassifyEdit(current, candidate *spec.ProjectSpec) (gen.Transition, error) {
	current, err := currentForEdit(current)
	if err != nil {
		return gen.Transition{}, fmt.Errorf("compiler: current spec: %w", err)
	}
	currentABI, err := extensionABI(current)
	if err != nil {
		return gen.Transition{}, fmt.Errorf("compiler: current spec: %w", err)
	}
	candidateABI, err := extensionABI(candidate)
	if err != nil {
		return gen.Transition{}, fmt.Errorf("compiler: candidate spec: %w", err)
	}
	return gen.ClassifyTransition(currentABI, candidateABI)
}

// classifyInWorkspace is ClassifyEdit against a project on disk. The two specs
// can't tell whether a resource's first hook is safe: hooks the user wrote
// before they were removed from the spec are still in the extension package, and
// wiring them to the new contract may not compile. The transition is additive
// only when no such code exists (ADR-001 §40).
//
// It fails when a first hook needs that answer and workspace is empty.
func classifyInWorkspace(current, candidate *spec.ProjectSpec, workspace string) (gen.Transition, error) {
	transition, err := ClassifyEdit(current, candidate)
	if err != nil || transition.Class != gen.ClassAdditive {
		return transition, err
	}
	hooked := map[spec.ID]bool{}
	for _, resource := range current.Resources {
		hooked[resource.ID] = len(resource.Hooks) > 0
	}
	var breaking []string
	for _, resource := range candidate.Resources {
		if len(resource.Hooks) == 0 || hooked[resource.ID] {
			continue
		}
		if workspace == "" {
			return gen.Transition{}, fmt.Errorf("compiler: classifying the first hook of resource %s needs a workspace directory", resource.ID)
		}
		dir := gen.ExtensionPackageDirForCodeName(resource.CodeName)
		exists, err := hasHooks(workspace, dir)
		if err != nil {
			return gen.Transition{}, err
		}
		if exists {
			breaking = append(breaking, fmt.Sprintf("resource %s: hook contract introduced over the existing code in %s", resource.ID, dir))
		}
	}
	if len(breaking) > 0 {
		sort.Strings(breaking)
		transition.Class, transition.Reasons = gen.ClassBreaking, breaking
	}
	return transition, nil
}

// Field visibility has no effect on the backend ABI. Only repair it here:
// compiling a stored revision must not silently expose a hidden field.
func currentForEdit(current *spec.ProjectSpec) (*spec.ProjectSpec, error) {
	ds := spec.Validate(current)
	if len(ds) == 0 {
		return current, nil
	}
	if ds.Has(spec.CodeMissingFormField) {
		repaired, err := spec.WithRequiredFormFields(current)
		if err != nil {
			return nil, err
		}
		current = repaired
	}
	return withoutLegacySpecIssues(current)
}

func withoutLegacySpecIssues(current *spec.ProjectSpec) (*spec.ProjectSpec, error) {
	if len(spec.Validate(current)) == 0 {
		return current, nil
	}
	base, err := spec.WithoutEdgeApostropheDefaults(current)
	if err != nil {
		return nil, err
	}
	if len(spec.Validate(base)) == 0 {
		return base, nil
	}
	if spec.Validate(base).OnlyDuplicateFieldRefs() {
		repaired, err := spec.WithoutDuplicateFieldRefs(base)
		if err != nil {
			return nil, err
		}
		if len(spec.Validate(repaired)) == 0 {
			return repaired, nil
		}
	}
	return current, nil
}

func extensionABI(s *spec.ProjectSpec) (gen.ABI, error) {
	g, err := graph.Build(s)
	if err != nil {
		return gen.ABI{}, fmt.Errorf("compiler: %w", err)
	}
	return gen.ExtensionABI(g)
}
