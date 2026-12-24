import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { DeployArea } from "./DeployArea";
import { jsonResponse } from "../test/http";

// mockApi answers each control-plane path from a table so DeployArea drives the
// real client over a stubbed fetch.
function mockApi(routes: (url: string) => { status: number; body?: unknown }) {
  globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
    const url = typeof input === "string" ? input : input.toString();
    const { status, body } = routes(url);
    return jsonResponse(status, body);
  }) as unknown as typeof fetch;
}

afterEach(() => vi.restoreAllMocks());

const ORG = { id: 7, name: "Acme", slug: "acme" };
const PROJECT = { id: 3, organization_id: 7, name: "Acme CRM", slug: "acme-crm" };

async function selectAcmeCRM() {
  const user = userEvent.setup();
  await screen.findByRole("option", { name: "Acme" });
  await user.selectOptions(screen.getByRole("combobox", { name: "Organization" }), "7");
  await user.selectOptions(await screen.findByRole("combobox", { name: "Project" }), "3");
}

describe("DeployArea", () => {
  it("lists build history and live-tails the selected build's logs (read from Cloud)", async () => {
    // A settled build, so polling stops after one tick — deterministic.
    const JOB = { id: 1, project_id: 3, status: "succeeded", cloud_status: "succeeded", artifact_digest: "sha256:cafe" };
    const LOGS = [{ timestamp: "2026-01-01T00:00:00Z", stream: "build", message: "cloning repo" }];
    mockApi((url) => {
      if (url.endsWith("/organizations")) return { status: 200, body: { data: [ORG] } };
      if (url.endsWith(`/organizations/${ORG.id}/projects`)) return { status: 200, body: { data: [PROJECT] } };
      if (url.endsWith(`/projects/${PROJECT.id}/build-jobs`)) return { status: 200, body: { data: [JOB] } };
      if (url.includes(`/build-jobs/${JOB.id}/logs`)) return { status: 200, body: { data: LOGS } };
      if (url.endsWith(`/build-jobs/${JOB.id}`)) return { status: 200, body: { data: JOB } };
      return { status: 404 };
    });

    render(<DeployArea />);
    await selectAcmeCRM();

    // The build history lists the job...
    expect(await screen.findByRole("list", { name: "Build history" })).toHaveTextContent("build #1");
    // ...and its logs are relayed from Cloud and rendered.
    expect(await screen.findByText(/cloning repo/)).toBeInTheDocument();
    expect(screen.getByText(/sha256:cafe/)).toBeInTheDocument();
  });

  it("clears the previous deployment and target when selecting a different build", async () => {
    const jobs = [
      { id: 5, project_id: PROJECT.id, status: "succeeded", cloud_build_id: "bld_5" },
      { id: 4, project_id: PROJECT.id, status: "succeeded", cloud_build_id: "bld_4" },
    ];
    const environments = [
      { id: "env_prod", name: "production", kind: "persistent" },
      { id: "env_stg", name: "staging", kind: "persistent" },
    ];
    mockApi((url) => {
      if (url.endsWith("/organizations")) return { status: 200, body: { data: [ORG] } };
      if (url.endsWith(`/organizations/${ORG.id}/projects`)) return { status: 200, body: { data: [PROJECT] } };
      if (url.endsWith(`/projects/${PROJECT.id}/build-jobs`)) return { status: 200, body: { data: jobs } };
      if (url.includes("/build-jobs/") && url.includes("/logs")) return { status: 200, body: { data: [] } };
      const job = jobs.find(({ id }) => url.endsWith(`/build-jobs/${id}`));
      if (job) return { status: 200, body: { data: job } };
      if (url.endsWith(`/projects/${PROJECT.id}/environments`)) return { status: 200, body: { data: environments } };
      if (url.endsWith(`/projects/${PROJECT.id}/environments/env_prod/deployments`)) {
        return {
          status: 202,
          body: { data: { id: "dep_5", environment_id: "env_prod", build_id: "bld_5", status: "healthy" } },
        };
      }
      return { status: 404 };
    });

    render(<DeployArea />);
    await selectAcmeCRM();
    const user = userEvent.setup();
    await screen.findByRole("option", { name: /production/ });
    await user.selectOptions(screen.getByRole("combobox", { name: "Target environment" }), "env_prod");
    await user.click(screen.getByRole("button", { name: "Deploy build to production" }));
    expect(await screen.findByLabelText("Deployment status")).toHaveTextContent("Live");

    await user.click(screen.getByRole("button", { name: /build #4/ }));

    expect(screen.queryByLabelText("Deployment status")).not.toBeInTheDocument();
    await screen.findByRole("option", { name: /production/ });
    expect(screen.getByRole("combobox", { name: "Target environment" })).toHaveValue("");
  });

  // #245: the log pane belongs to the selected build, so nothing of the previous
  // one may stay under the new build's header.
  it.each(["failed", "running"])("clears the previous build's logs and error when selecting a %s build", async (status) => {
    const jobs = [
      { id: 6, project_id: PROJECT.id, status: "failed" },
      { id: 5, project_id: PROJECT.id, status },
      { id: 4, project_id: PROJECT.id, status: "running" },
    ];
    const answer = (url: string) => {
      if (url.endsWith("/organizations")) return { status: 200, body: { data: [ORG] } };
      if (url.endsWith(`/organizations/${ORG.id}/projects`)) return { status: 200, body: { data: [PROJECT] } };
      if (url.endsWith(`/projects/${PROJECT.id}/build-jobs`)) return { status: 200, body: { data: jobs } };
      if (url.includes("/build-jobs/6/logs")) {
        return { status: 200, body: { data: [{ timestamp: "2026-01-01T00:00:00Z", message: "line from build 6" }] } };
      }
      if (url.includes("/build-jobs/4/logs")) return { status: 500, body: { error: { code: "internal", message: "logs of build 4 failed" } } };
      const job = jobs.find(({ id }) => url.endsWith(`/build-jobs/${id}`));
      return job ? { status: 200, body: { data: job } } : { status: 404 };
    };
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.includes("/build-jobs/5/logs")) return new Promise<Response>(() => {}); // never answers
      const { status: code, body } = answer(url);
      return jsonResponse(code, body);
    }) as unknown as typeof fetch;

    render(<DeployArea />);
    await selectAcmeCRM();
    const user = userEvent.setup();
    expect(await screen.findByText(/line from build 6/)).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /build #5/ }));
    expect(screen.getByLabelText("Build logs")).toHaveTextContent(/^Waiting for logs…$/);

    await user.click(screen.getByRole("button", { name: /build #4/ }));
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /build #5/ }));
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("says a finished build has no logs only once they have loaded", async () => {
    const job = { id: 1, project_id: PROJECT.id, status: "failed" };
    mockApi((url) => {
      if (url.endsWith("/organizations")) return { status: 200, body: { data: [ORG] } };
      if (url.endsWith(`/organizations/${ORG.id}/projects`)) return { status: 200, body: { data: [PROJECT] } };
      if (url.endsWith(`/projects/${PROJECT.id}/build-jobs`)) return { status: 200, body: { data: [job] } };
      if (url.includes("/build-jobs/1/logs")) return { status: 200, body: { data: [] } };
      if (url.endsWith("/build-jobs/1")) return { status: 200, body: { data: job } };
      return { status: 404 };
    });
    render(<DeployArea />);
    await selectAcmeCRM();
    expect(await screen.findByText("No logs.")).toBeInTheDocument();
  });

  it("shows an empty state for a project with no builds", async () => {
    mockApi((url) => {
      if (url.endsWith("/organizations")) return { status: 200, body: { data: [ORG] } };
      if (url.endsWith(`/organizations/${ORG.id}/projects`)) return { status: 200, body: { data: [PROJECT] } };
      if (url.endsWith(`/projects/${PROJECT.id}/build-jobs`)) return { status: 200, body: { data: [] } };
      return { status: 404 };
    });

    render(<DeployArea />);
    await selectAcmeCRM();

    expect(await screen.findByText(/no builds yet/i)).toBeInTheDocument();
  });

  // #246: a build request can outlive the project it was made on.
  describe("when the project is switched while a build is being requested", () => {
    const BETA = { id: 4, organization_id: 7, name: "Beta", slug: "beta" };

    // requestAndSwitch requests a build of Acme CRM and switches to Beta before
    // the answer. The returned function delivers the answer.
    async function requestAndSwitch() {
      let answer!: (r: Response) => void;
      globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === "string" ? input : input.toString();
        if (init?.method === "POST" && url.endsWith(`/projects/${PROJECT.id}/deploy`)) {
          return new Promise<Response>((resolve) => (answer = resolve));
        }
        if (url.endsWith("/organizations")) return jsonResponse(200, { data: [ORG] });
        if (url.endsWith(`/organizations/${ORG.id}/projects`)) return jsonResponse(200, { data: [PROJECT, BETA] });
        if (url.endsWith("/build-jobs")) return jsonResponse(200, { data: [] });
        if (url.includes("/logs")) return jsonResponse(200, { data: [] });
        if (url.endsWith("/build-jobs/11")) return jsonResponse(200, { data: JOB });
        return jsonResponse(404, {});
      }) as unknown as typeof fetch;

      render(<DeployArea />);
      await selectAcmeCRM();
      const user = userEvent.setup();
      await user.click(screen.getByRole("button", { name: "Build current revision" }));
      await user.selectOptions(screen.getByRole("combobox", { name: "Project" }), String(BETA.id));
      return {
        user,
        respond: (status: number, body: unknown) => act(async () => answer(jsonResponse(status, body))),
      };
    }
    const JOB = { id: 11, project_id: PROJECT.id, status: "failed" };

    it("keeps the build out of the other project's history", async () => {
      const { respond } = await requestAndSwitch();
      await respond(202, { data: JOB });
      expect(screen.getByRole("list", { name: "Build history" })).toHaveTextContent(/no builds yet/i);
      expect(screen.queryByLabelText("Build #11")).not.toBeInTheDocument();
    });

    it("shows the build if its project is selected again by then", async () => {
      const { user, respond } = await requestAndSwitch();
      await user.selectOptions(screen.getByRole("combobox", { name: "Project" }), String(PROJECT.id));
      await respond(202, { data: JOB });
      expect(await screen.findByLabelText("Build #11")).toBeInTheDocument();
    });

    it("doesn't block the other project's build or show it the failure", async () => {
      const { respond } = await requestAndSwitch();
      expect(screen.getByRole("button", { name: "Build current revision" })).toBeEnabled();
      await respond(500, { error: { code: "internal", message: "could not enqueue the deploy" } });
      expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    });
  });
});
