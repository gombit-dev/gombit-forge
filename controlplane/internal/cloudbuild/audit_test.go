package cloudbuild_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/gombit-dev/gombit-forge/controlplane/internal/audit"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/cloudclient"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/org"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/project"
)

// auditEvents returns the audit trail of the fixture project's organization,
// newest first.
func (f *routesFixture) auditEvents(t *testing.T) []audit.Event {
	t.Helper()
	events, err := audit.List(context.Background(), f.db, audit.Filter{OrganizationID: 7})
	if err != nil {
		t.Fatalf("list audit events: %v", err)
	}
	return events
}

// TestDeployActionsAreAudited: every action that makes Cloud build, provision or
// deploy something leaves exactly one event saying who did what to which target
// (DESIGN.md §23, #210).
func TestDeployActionsAreAudited(t *testing.T) {
	cloud := &fakeLogs{
		envs:       []cloudclient.Environment{{ID: "env_prod", Name: "production"}},
		previewEnv: cloudclient.Environment{ID: "env_pr42", Name: "preview-r42"},
		deployment: cloudclient.Deployment{ID: "dep_1", EnvironmentID: "env_prod"},
	}
	fx := newRoutesFixtureWithLogs(t,
		fakeProjects{proj: cloudLinked("prj_cloud"), head: project.Revision{ID: 42}, hasHead: true}, fakeAuthz{}, cloud)
	user := fx.seedUser(t, "dev@example.test")
	cookie := fx.cookie(t, user)

	recorded := 0
	for _, tc := range []struct {
		name, path string
		body       map[string]any
		action     audit.Action
		targetType string
		targetID   func() string
	}{
		{"deploy", "/api/v1/projects/1/deploy", nil, audit.ActionDeployTriggered, "build_job", func() string {
			jobs, err := fx.jobs.ListForProject(context.Background(), 1)
			if err != nil || len(jobs) != 1 {
				t.Fatalf("build jobs = %+v, %v", jobs, err)
			}
			return strconv.FormatUint(uint64(jobs[0].ID), 10)
		}},
		{"preview", "/api/v1/projects/1/preview-environments", map[string]any{},
			audit.ActionPreviewTriggered, "revision", func() string { return "42" }},
		{"deploy to environment", "/api/v1/projects/1/environments/env_prod/deployments", map[string]any{"build_id": "bld_1"},
			audit.ActionDeployTriggered, "environment", func() string { return "env_prod" }},
		{"rollback", "/api/v1/projects/1/environments/env_prod/rollback", nil,
			audit.ActionDeployTriggered, "environment", func() string { return "env_prod" }},
	} {
		args := []any{cookie}
		if tc.body != nil {
			args = append(args, tc.body)
		}
		if resp := fx.api.Post(tc.path, args...); resp.Code >= 300 {
			t.Fatalf("%s → %d: %s", tc.name, resp.Code, resp.Body.String())
		}
		events := fx.auditEvents(t)
		if len(events) != recorded+1 {
			t.Errorf("%s recorded %d events, want 1", tc.name, len(events)-recorded)
			recorded = len(events)
			continue
		}
		recorded++
		e := events[0]
		if e.Action != tc.action || e.TargetType != tc.targetType || e.TargetID != tc.targetID() ||
			e.ActorUserID == nil || *e.ActorUserID != user {
			t.Errorf("%s recorded %+v, want %s by user %d on %s %s", tc.name, e, tc.action, user, tc.targetType, tc.targetID())
		}
	}
}

// TestUnauditedDeployDoesNotHappen: when the audit event can't be written, the
// request fails and neither a build job nor anything on Cloud is created.
func TestUnauditedDeployDoesNotHappen(t *testing.T) {
	cloud := &fakeLogs{envs: []cloudclient.Environment{{ID: "env_prod"}}}
	fx := newRoutesFixtureWithLogs(t,
		fakeProjects{proj: cloudLinked("prj_cloud"), head: project.Revision{ID: 42}, hasHead: true}, fakeAuthz{}, cloud)
	cookie := fx.cookie(t, fx.seedUser(t, "dev@example.test"))
	if err := fx.db.Migrator().DropTable(&audit.Event{}); err != nil {
		t.Fatal(err)
	}

	for path, body := range map[string]map[string]any{
		"/api/v1/projects/1/deploy":                            {},
		"/api/v1/projects/1/preview-environments":              {},
		"/api/v1/projects/1/environments/env_prod/deployments": {"build_id": "bld_1"},
		"/api/v1/projects/1/environments/env_prod/rollback":    {},
	} {
		if resp := fx.api.Post(path, cookie, body); resp.Code != http.StatusInternalServerError {
			t.Errorf("%s → %d, want 500: %s", path, resp.Code, resp.Body.String())
		}
	}
	if jobs, err := fx.jobs.ListForProject(context.Background(), 1); err != nil || len(jobs) != 0 {
		t.Errorf("build jobs = %+v, %v; want none", jobs, err)
	}
	if cloud.gotPreviewName != "" || cloud.gotBuildID != "" || cloud.didRollback {
		t.Errorf("Cloud was called without an audit event: preview=%q build=%q rollback=%v",
			cloud.gotPreviewName, cloud.gotBuildID, cloud.didRollback)
	}
}

// TestRefusedDeployIsNotAudited: a request Forge itself turns down triggered
// nothing, so it leaves no event.
func TestRefusedDeployIsNotAudited(t *testing.T) {
	cloud := &fakeLogs{envs: []cloudclient.Environment{{ID: "env_prod"}}}
	fx := newRoutesFixtureWithLogs(t,
		fakeProjects{proj: cloudLinked("prj_cloud"), head: project.Revision{ID: 42}, hasHead: true},
		fakeAuthz{err: org.ErrForbidden}, cloud)
	cookie := fx.cookie(t, fx.seedUser(t, "outsider@example.test"))

	for path, body := range map[string]map[string]any{
		"/api/v1/projects/1/deploy":                            {},
		"/api/v1/projects/1/preview-environments":              {},
		"/api/v1/projects/1/environments/env_prod/deployments": {"build_id": "bld_1"},
		"/api/v1/projects/1/environments/env_prod/rollback":    {},
	} {
		if resp := fx.api.Post(path, cookie, body); resp.Code != http.StatusNotFound {
			t.Errorf("%s → %d, want 404: %s", path, resp.Code, resp.Body.String())
		}
	}
	if events := fx.auditEvents(t); len(events) != 0 {
		t.Errorf("refused requests were audited: %+v", events)
	}
}

// TestTriggerCloudRefusesIsAudited: the event is written before Cloud is asked,
// so a deploy Cloud turns down still shows who tried it.
func TestTriggerCloudRefusesIsAudited(t *testing.T) {
	cloud := &fakeLogs{
		envs:      []cloudclient.Environment{{ID: "env_prod"}},
		deployErr: &cloudclient.Error{Status: http.StatusConflict, Code: "conflict", Message: "a deployment is in progress"},
	}
	fx := newRoutesFixtureWithLogs(t, fakeProjects{proj: cloudLinked("prj_cloud")}, fakeAuthz{}, cloud)
	cookie := fx.cookie(t, fx.seedUser(t, "dev@example.test"))

	resp := fx.api.Post("/api/v1/projects/1/environments/env_prod/deployments", cookie, map[string]any{"build_id": "bld_1"})
	if resp.Code != http.StatusConflict {
		t.Fatalf("deploy → %d, want 409: %s", resp.Code, resp.Body.String())
	}
	if events := fx.auditEvents(t); len(events) != 1 || events[0].Action != audit.ActionDeployTriggered {
		t.Fatalf("events = %+v, want one deploy.triggered", events)
	}
}
