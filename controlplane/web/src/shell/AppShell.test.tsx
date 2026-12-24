import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SessionProvider, useSession } from "../auth/session";
import { jsonResponse } from "../test/http";
import { AppShell } from "./AppShell";

// Shows the shell only while signed in, as App does.
function SignedIn() {
  const { status } = useSession();
  return status === "authenticated" ? <AppShell /> : <p>{status}</p>;
}

// renderShell signs in through /me; logout answers POST /auth/logout, one reply
// per attempt.
async function renderShell(logout: () => Promise<Response>) {
  globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
    const url = typeof input === "string" ? input : input.toString();
    if (url.endsWith("/auth/logout")) {
      return logout();
    }
    return jsonResponse(200, { data: { id: 5, email: "grace@example.test" } });
  }) as unknown as typeof fetch;
  render(
    <MemoryRouter>
      <SessionProvider>
        <SignedIn />
      </SessionProvider>
    </MemoryRouter>,
  );
  return screen.findByRole("button", { name: "Sign out" });
}

afterEach(() => vi.restoreAllMocks());

describe("AppShell sign-out", () => {
  // Without a handler the rejection is also unhandled, which fails the run.
  it.each([
    ["the server refuses", async () => jsonResponse(500, { error: { code: "internal", message: "logout" } })],
    [
      "the network is down",
      async () => {
        throw new TypeError("Failed to fetch");
      },
    ],
  ])("says so and stays signed in when %s", async (_, logout) => {
    const button = await renderShell(logout);
    await userEvent.setup().click(button);

    expect(await screen.findByRole("alert")).toHaveTextContent(/sign-out failed/i);
    expect(screen.getByText("grace@example.test")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Sign out" })).toBeEnabled();
  });

  it("disables the button in flight, and clears the error on a retry that works", async () => {
    const replies: ((r: Response) => void)[] = [];
    const button = await renderShell(() => new Promise((resolve) => replies.push(resolve)));
    const user = userEvent.setup();

    await user.click(button);
    expect(button).toBeDisabled();
    await waitFor(() => expect(replies).toHaveLength(1));
    replies[0](jsonResponse(500, { error: { code: "internal", message: "logout" } }));
    expect(await screen.findByRole("alert")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Sign out" }));
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    await waitFor(() => expect(replies).toHaveLength(2));
    replies[1](jsonResponse(204));
    expect(await screen.findByText("anonymous")).toBeInTheDocument();
  });
});
