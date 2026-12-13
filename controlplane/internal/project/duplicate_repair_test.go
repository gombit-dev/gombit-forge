package project_test

import (
	"context"
	"testing"

	"github.com/gombit-dev/gombit-forge/controlplane/internal/dbtest"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/project"
	"github.com/gombit-dev/gombit-forge/internal/spec"
)

// TestUpdateBehaviorRepairsStoredDuplicateFieldRef covers #279: a head saved
// before duplicate_field_reference was reported can repeat a field in one list.
// An edit that removes the repeat must commit, and an edit that keeps it must be
// rejected as an invalid spec.
func TestUpdateBehaviorRepairsStoredDuplicateFieldRef(t *testing.T) {
	db := dbtest.DB(t)
	seedFKDeps(t, db)
	svc := project.NewService(db)
	ctx := context.Background()
	p, err := svc.CreateProject(ctx, 1, "Acme", "acme", 7)
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := svc.AddResource(ctx, p.ID, "Order", "Orders", 7); err != nil {
		t.Fatalf("add resource: %v", err)
	}
	resID := headSpec(t, svc, p.ID).Resources[0].ID
	if _, err := svc.AddField(ctx, p.ID, resID, project.FieldInput{Label: "Name", Type: spec.TypeString}, 7); err != nil {
		t.Fatalf("add field: %v", err)
	}
	nameID := headSpec(t, svc, p.ID).Resources[0].Fields[0].ID
	behavior := spec.ResourceBehavior{
		CreateEnabled: true, UpdateEnabled: true, DeleteEnabled: true, AdminVisible: true,
		ListFields: []spec.ID{nameID},
	}
	if res, err := svc.UpdateBehavior(ctx, p.ID, resID, behavior, 7); err != nil || res.Outcome != project.OutcomeCommitted {
		t.Fatalf("seed behavior: outcome=%s err=%v", res.Outcome, err)
	}

	// Append a head as an older release could have saved it, bypassing the
	// validation the service now applies.
	head, ok, err := svc.Head(ctx, p.ID)
	if err != nil || !ok {
		t.Fatalf("head: ok=%v err=%v", ok, err)
	}
	stored := headSpec(t, svc, p.ID)
	stored.Resources[0].Behavior.ListFields = []spec.ID{nameID, nameID}
	raw, err := spec.Marshal(stored)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	hash, err := spec.Hash(stored)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	legacy := project.Revision{
		ProjectID: p.ID, SpecVersion: stored.SpecVersion, SpecJSON: string(raw),
		SpecHash: hash, ParentRevisionID: &head.ID, CreatedBy: 7,
	}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatalf("insert legacy head: %v", err)
	}
	if err := db.Model(&project.Project{}).Where("id = ?", p.ID).Update("head_revision_id", legacy.ID).Error; err != nil {
		t.Fatalf("move head: %v", err)
	}
	if !spec.Validate(headSpec(t, svc, p.ID)).OnlyDuplicateFieldRefs() {
		t.Fatal("stored head should fail only on the repeated field")
	}

	keep := behavior
	keep.ListFields = []spec.ID{nameID, nameID}
	res, err := svc.UpdateBehavior(ctx, p.ID, resID, keep, 7)
	if err != nil {
		t.Fatalf("keep duplicate: %v", err)
	}
	if res.Outcome != project.OutcomeInvalidSpec {
		t.Errorf("an edit that keeps the repeat must be rejected; got %s", res.Outcome)
	}

	res, err = svc.UpdateBehavior(ctx, p.ID, resID, behavior, 7)
	if err != nil {
		t.Fatalf("remove duplicate: %v", err)
	}
	if res.Outcome != project.OutcomeCommitted || res.Class != "neutral" {
		t.Fatalf("removing the repeat outcome=%s class=%s, want committed/neutral", res.Outcome, res.Class)
	}
	if got := headSpec(t, svc, p.ID).Resources[0].Behavior.ListFields; len(got) != 1 || got[0] != nameID {
		t.Errorf("list_fields after repair = %v, want [%s]", got, nameID)
	}
}
