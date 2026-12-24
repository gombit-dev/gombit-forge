package project_test

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/gombit-dev/gombit-forge/controlplane/internal/project"
)

// TestCreateProjectWithTakenSlug: a slug is unique within its organization, so
// reusing one is a conflict the caller can fix, not a server error (#269).
func TestCreateProjectWithTakenSlug(t *testing.T) {
	f := newHTTPFixture(t)
	ctx := context.Background()
	ownerID := f.user(t, "owner@example.test")
	cookie := f.cookie(t, ownerID)
	var orgs []uint
	for _, slug := range []string{"acme", "globex"} {
		o, err := f.orgSvc.CreateOrganization(ctx, slug, slug, ownerID)
		if err != nil {
			t.Fatalf("create org: %v", err)
		}
		orgs = append(orgs, o.ID)
	}
	create := func(orgID uint) (int, string) {
		resp := f.api.Post("/api/v1/organizations/"+strconv.FormatUint(uint64(orgID), 10)+"/projects", cookie,
			map[string]any{"name": "CRM", "slug": "crm"})
		return resp.Code, resp.Body.String()
	}

	if code, body := create(orgs[0]); code != http.StatusCreated {
		t.Fatalf("first project = %d, want 201\n%s", code, body)
	}
	if code, body := create(orgs[0]); code != http.StatusConflict || !strings.Contains(body, "slug") {
		t.Errorf("same slug again = %d, want 409 naming the slug\n%s", code, body)
	}
	svc := project.NewService(f.db)
	if _, err := svc.CreateProject(ctx, orgs[0], "CRM", "crm", ownerID); !errors.Is(err, project.ErrSlugTaken) {
		t.Errorf("CreateProject = %v, want ErrSlugTaken", err)
	}
	if projects, err := svc.ListProjects(ctx, orgs[0]); err != nil || len(projects) != 1 {
		t.Errorf("projects = %+v, %v; want the first alone", projects, err)
	}
	if code, body := create(orgs[1]); code != http.StatusCreated {
		t.Errorf("same slug in another organization = %d, want 201\n%s", code, body)
	}
}
