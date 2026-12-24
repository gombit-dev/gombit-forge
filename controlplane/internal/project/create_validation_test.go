package project_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/gombit-dev/gombit-forge/controlplane/internal/project"
)

// TestCreateProjectRefusesWhatItsSpecWould: the first edit builds the project's
// spec from its row, and nothing can rename a project, so one whose name or slug
// the spec refuses could never be edited (#268).
func TestCreateProjectRefusesWhatItsSpecWould(t *testing.T) {
	f := newHTTPFixture(t)
	ctx := context.Background()
	ownerID := f.user(t, "owner@example.test")
	o, err := f.orgSvc.CreateOrganization(ctx, "Acme", "acme", ownerID)
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	cookie := f.cookie(t, ownerID)
	projects := "/api/v1/organizations/" + strconv.FormatUint(uint64(o.ID), 10) + "/projects"
	svc := project.NewService(f.db)

	for _, tc := range []struct{ name, projectName, slug, field string }{
		{"leading digit", "CRM", "2024-crm", "slug"},
		{"slug over 63 characters", "CRM", strings.Repeat("a", 64), "slug"},
		{"blank name", "   ", "crm", "name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := f.api.Post(projects, cookie, map[string]any{"name": tc.projectName, "slug": tc.slug})
			if resp.Code != http.StatusUnprocessableEntity {
				t.Fatalf("create = %d, want 422\n%s", resp.Code, resp.Body.String())
			}
			if !strings.Contains(resp.Body.String(), tc.field) {
				t.Errorf("the error doesn't name %q: %s", tc.field, resp.Body.String())
			}
			// The service holds the rule too, whatever the request's schema lets by.
			var invalid *project.InvalidProjectError
			if _, err := svc.CreateProject(ctx, o.ID, tc.projectName, tc.slug, ownerID); !errors.As(err, &invalid) {
				t.Errorf("CreateProject = %v, want an InvalidProjectError", err)
			}
		})
	}
	if left, err := svc.ListProjects(ctx, o.ID); err != nil || len(left) != 0 {
		t.Errorf("refused projects were created: %+v, %v", left, err)
	}

	// The longest slug it takes gives a project that can be edited.
	resp := f.api.Post(projects, cookie, map[string]any{"name": "CRM", "slug": strings.Repeat("a", 63)})
	if resp.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201\n%s", resp.Code, resp.Body.String())
	}
	var created struct {
		Data struct {
			ID uint `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	resp = f.api.Post("/api/v1/projects/"+strconv.FormatUint(uint64(created.Data.ID), 10)+"/resources", cookie,
		map[string]any{"label": "Order"})
	if resp.Code >= 300 {
		t.Errorf("first edit = %d, want it accepted\n%s", resp.Code, resp.Body.String())
	}
}
