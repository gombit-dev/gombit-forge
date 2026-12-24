import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { BuildTrigger } from "./BuildTrigger";
import { jsonResponse } from "../test/http";

afterEach(() => vi.restoreAllMocks());

describe("BuildTrigger", () => {
  it("builds the current revision on demand", async () => {
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if ((init?.method ?? "GET") === "POST" && url.endsWith("/projects/3/deploy")) {
        return jsonResponse(202, { data: { id: 7, project_id: 3, status: "queued" } });
      }
      return jsonResponse(404, {});
    }) as unknown as typeof fetch;

    const started = vi.fn();
    const user = userEvent.setup();
    render(<BuildTrigger projectID={3} onBuildStarted={started} />);

    await user.click(screen.getByRole("button", { name: /build current revision/i }));
    await waitFor(() => expect(started).toHaveBeenCalledWith(expect.objectContaining({ id: 7, status: "queued" })));
  });

  it("auto-rebuilds — debounced — when the head revision advances, and not before", async () => {
    vi.useFakeTimers();
    try {
      let head = 5;
      let deploys = 0;
      globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === "string" ? input : input.toString();
        const method = init?.method ?? "GET";
        if (method === "GET" && url.endsWith("/projects/3")) {
          return jsonResponse(200, { data: { id: 3, head_revision_id: head } });
        }
        if (method === "POST" && url.endsWith("/projects/3/deploy")) {
          deploys += 1;
          return jsonResponse(202, { data: { id: 100 + deploys, project_id: 3, status: "queued" } });
        }
        return jsonResponse(404, {});
      }) as unknown as typeof fetch;

      const started = vi.fn();
      render(<BuildTrigger projectID={3} onBuildStarted={started} />);

      // Enable auto-rebuild; the first poll establishes the baseline (head r5) and
      // must NOT rebuild what's already current.
      fireEvent.click(screen.getByRole("checkbox", { name: /auto-rebuild on changes/i }));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(deploys).toBe(0);

      // A committed edit advances the head; the next poll detects it but the build
      // is debounced — still nothing at the poll tick.
      head = 6;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000); // POLL_MS — detect the change
      });
      expect(deploys).toBe(0);

      // After the debounce window settles, exactly one rebuild fires for r6.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000); // DEBOUNCE_MS — settle → rebuild
      });
      expect(deploys).toBe(1);
      expect(started).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  // rebuildServer serves project 3 at a movable head; each deploy POST takes the
  // next outcome (the last one repeats) and freezes the head, as Forge does. The
  // reply takes replyMS, by which time the build is already enqueued.
  function rebuildServer(outcomes: ("ok" | "down")[]) {
    const server = { head: 5, posts: 0, built: [] as number[], replyMS: 0 };
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if ((init?.method ?? "GET") === "POST" && url.endsWith("/projects/3/deploy")) {
        const outcome = outcomes[Math.min(server.posts, outcomes.length - 1)];
        server.posts += 1;
        if (outcome === "ok") {
          server.built.push(server.head);
        }
        if (server.replyMS > 0) {
          await new Promise((resolve) => setTimeout(resolve, server.replyMS));
        }
        if (outcome === "down") {
          return jsonResponse(503, { error: { code: "unavailable", message: "queue is down" } });
        }
        return jsonResponse(202, { data: { id: 100 + server.posts, project_id: 3, status: "queued" } });
      }
      if (url.endsWith("/projects/3")) {
        return jsonResponse(200, { data: { id: 3, head_revision_id: server.head } });
      }
      return jsonResponse(404, {});
    }) as unknown as typeof fetch;
    return server;
  }

  const advance = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));

  // Enables auto-rebuild at r5, commits r6 and runs up to its first deploy POST.
  async function watchThenCommit(server: { head: number }) {
    render(<BuildTrigger projectID={3} onBuildStarted={vi.fn()} />);
    fireEvent.click(screen.getByRole("checkbox", { name: /auto-rebuild on changes/i }));
    await advance(0);
    server.head = 6;
    await advance(4000); // the poll sees r6
    await advance(4000); // it settles: the first POST
  }

  describe("when the build can't be enqueued", () => {
    beforeEach(() => void vi.useFakeTimers());
    afterEach(() => void vi.useRealTimers());

    it("reports it and retries the same revision until it is", async () => {
      const server = rebuildServer(["down", "ok"]);
      await watchThenCommit(server);
      expect(server.posts).toBe(1);
      expect(screen.getByText(/couldn't start the build of r6: queue is down/i)).toBeInTheDocument();
      expect(screen.queryByText(/last built r6/i)).not.toBeInTheDocument();

      await advance(8000);
      expect(server.built).toEqual([6]);
      expect(screen.getByText(/last built r6/i)).toBeInTheDocument();

      await advance(120_000); // built: nothing left to retry
      expect(server.posts).toBe(2);
    });

    it("backs off while it keeps failing", async () => {
      const server = rebuildServer(["down"]);
      await watchThenCommit(server);
      await advance(10 * 60_000);
      // Every 4s would be 150; doubling to a one-minute cap is about a dozen.
      expect(server.posts).toBeGreaterThan(8);
      expect(server.posts).toBeLessThan(16);
    });

    it("moves on to a newer revision instead of the one that failed", async () => {
      const server = rebuildServer(["down", "ok"]);
      await watchThenCommit(server);
      server.head = 7;
      await advance(60_000);
      expect(server.built).toEqual([7]);
      expect(screen.getByText(/last built r7/i)).toBeInTheDocument();
    });

    it("does not repeat a revision built by hand in the meantime", async () => {
      const server = rebuildServer(["down", "ok"]);
      await watchThenCommit(server);
      fireEvent.click(screen.getByRole("button", { name: /build current revision/i }));
      await advance(60_000);
      expect(server.built).toEqual([6]);
      expect(screen.getByText(/last built r6/i)).toBeInTheDocument();
    });

    it("waits for a manual build still in flight when the retry comes due", async () => {
      const server = rebuildServer(["down", "ok"]);
      await watchThenCommit(server);
      await advance(7000);
      server.replyMS = 2000; // answered at 9s; the retry is due at 8s
      fireEvent.click(screen.getByRole("button", { name: /build current revision/i }));
      await advance(60_000);
      expect(server.built).toEqual([6]);
      expect(screen.getByText(/last built r6/i)).toBeInTheDocument();
    });

    it("still retries when that manual build fails too", async () => {
      const server = rebuildServer(["down", "down", "ok"]);
      await watchThenCommit(server);
      await advance(7000);
      server.replyMS = 2000;
      fireEvent.click(screen.getByRole("button", { name: /build current revision/i }));
      await advance(60_000);
      expect(server.built).toEqual([6]);
      expect(screen.getByText(/last built r6/i)).toBeInTheDocument();
    });
  });
});
