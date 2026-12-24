import { useState } from "react";
import { NavLink, Outlet } from "react-router-dom";
import { describeError } from "../api/client";
import { useSession } from "../auth/session";
import { AREAS } from "./areas";

// The authenticated app shell: a header naming the product and the current user,
// primary navigation across the four editor areas, and an outlet the active
// area renders into.
export function AppShell() {
  const { user, logout } = useSession();
  const [signingOut, setSigningOut] = useState(false);
  const [signOutError, setSignOutError] = useState<string | null>(null);

  // logout() rejects when the server did not end the session, which leaves the
  // user signed in: say so, rather than let the click look ignored. On success
  // the session turns anonymous and the sign-in view replaces this shell.
  async function onSignOut() {
    setSignOutError(null);
    setSigningOut(true);
    try {
      await logout();
    } catch (err) {
      setSignOutError(describeError(err));
    } finally {
      setSigningOut(false);
    }
  }

  return (
    <div className="shell">
      <header className="shell-header">
        <span className="brand">Forge</span>
        <nav className="areas" aria-label="Editor areas">
          {AREAS.map((area) => (
            <NavLink
              key={area.path}
              to={`/${area.path}`}
              className={({ isActive }) => (isActive ? "area-link active" : "area-link")}
            >
              {area.label}
            </NavLink>
          ))}
        </nav>
        <div className="session">
          {user && <span className="user-email">{user.email}</span>}
          <button type="button" onClick={() => void onSignOut()} disabled={signingOut}>
            {signingOut ? "Signing out…" : "Sign out"}
          </button>
        </div>
      </header>
      {signOutError && (
        <p role="alert" className="error shell-error">
          Sign-out failed, please try again: {signOutError}
        </p>
      )}
      <main className="shell-main">
        <Outlet />
      </main>
    </div>
  );
}
