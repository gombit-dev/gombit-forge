package exportjob_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/gombit-dev/gombit-forge/controlplane/internal/audit"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/exportjob"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/org"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/project"
)

// exportable is a project in organization 8 with a revision to export.
func exportable() fakeProjects {
	return fakeProjects{
		proj: project.Project{ID: 3, OrganizationID: 8},
		head: project.Revision{ID: 77, ProjectID: 3}, headOK: true,
	}
}

func (f *routesFixture) auditEvents(t *testing.T) []audit.Event {
	t.Helper()
	events, err := audit.List(context.Background(), f.db, audit.Filter{OrganizationID: 8})
	if err != nil {
		t.Fatalf("list audit events: %v", err)
	}
	return events
}

func (f *routesFixture) jobCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.Model(&exportjob.ExportJob{}).Count(&n).Error; err != nil {
		t.Fatalf("count export jobs: %v", err)
	}
	return n
}

// TestExportIsAudited: an export copies the organization's source out of Forge,
// so it leaves one event saying who asked for it (DESIGN.md §23, #260).
func TestExportIsAudited(t *testing.T) {
	f := newRoutesFixture(t, exportable(), fakeAuthz{})
	user := seedUser(t, f.db, "exporter@example.test")

	resp := f.api.Post("/api/v1/projects/3/export/github", f.cookie(t, user),
		map[string]any{"name": "my-app", "private": true})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("export → %d, want 202: %s", resp.Code, resp.Body.String())
	}
	var job exportjob.ExportJob
	if err := f.db.First(&job).Error; err != nil {
		t.Fatalf("load export job: %v", err)
	}

	events := f.auditEvents(t)
	if len(events) != 1 {
		t.Fatalf("export recorded %d events, want 1: %+v", len(events), events)
	}
	e := events[0]
	if e.Action != audit.ActionSourceExported || e.TargetType != "export_job" ||
		e.TargetID != strconv.FormatUint(uint64(job.ID), 10) || e.ActorUserID == nil || *e.ActorUserID != user {
		t.Errorf("export recorded %+v, want %s by user %d on export_job %d", e, audit.ActionSourceExported, user, job.ID)
	}
}

// TestUnauditedExportDoesNotHappen: if the event can't be written, no job is
// queued either, so source never leaves without a trail.
func TestUnauditedExportDoesNotHappen(t *testing.T) {
	f := newRoutesFixture(t, exportable(), fakeAuthz{})
	cookie := f.cookie(t, seedUser(t, f.db, "exporter@example.test"))
	if err := f.db.Migrator().DropTable(&audit.Event{}); err != nil {
		t.Fatal(err)
	}

	resp := f.api.Post("/api/v1/projects/3/export/github", cookie, map[string]any{"name": "my-app", "private": true})
	if resp.Code != http.StatusInternalServerError {
		t.Errorf("export → %d, want 500: %s", resp.Code, resp.Body.String())
	}
	if n := f.jobCount(t); n != 0 {
		t.Errorf("%d export jobs queued without an audit event, want 0", n)
	}
}

// TestRefusedExportIsNotAudited: a request that queues nothing records nothing.
func TestRefusedExportIsNotAudited(t *testing.T) {
	for _, tc := range []struct {
		name  string
		authz fakeAuthz
		repo  string
		want  int
	}{
		{"not allowed", fakeAuthz{err: org.ErrForbidden}, "my-app", http.StatusNotFound},
		{"blank repository name", fakeAuthz{}, "   ", http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoutesFixture(t, exportable(), tc.authz)
			cookie := f.cookie(t, seedUser(t, f.db, "exporter@example.test"))
			resp := f.api.Post("/api/v1/projects/3/export/github", cookie, map[string]any{"name": tc.repo, "private": true})
			if resp.Code != tc.want {
				t.Errorf("export → %d, want %d: %s", resp.Code, tc.want, resp.Body.String())
			}
			if events := f.auditEvents(t); len(events) != 0 {
				t.Errorf("refused export was audited: %+v", events)
			}
		})
	}
}
