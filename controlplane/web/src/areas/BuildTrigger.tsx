import { useCallback, useEffect, useRef, useState } from "react";
import { describeError } from "../api/client";
import { triggerDeploy, type BuildJob } from "../api/deploy";
import { getProject } from "../api/projects";

// How often auto-rebuild checks the project's head revision, and how long it
// waits for edits to settle before rebuilding. The debounce is what keeps a burst
// of saved edits from each kicking a build — the rebuild fires once, after the
// head revision has been stable for DEBOUNCE_MS (DESIGN.md §16: not per keystroke).
const POLL_MS = 4000;
const DEBOUNCE_MS = 4000;

// How long auto-rebuild waits before retrying a build it couldn't enqueue. The
// wait doubles up to the maximum, so an outage isn't met with a request every few
// seconds for as long as the tab is open.
const RETRY_MS = 8000;
const RETRY_MAX_MS = 60_000;

// BuildTrigger starts Cloud builds for a project's current revision (#71): a
// manual "Build current revision" action, and an opt-in "auto-rebuild on changes"
// that watches the head revision and rebuilds — debounced — whenever the editor
// commits a meaningful change. Builds are asynchronous (D8): this enqueues one and
// hands the new job up; the Deploy area tracks it. Auto-rebuild only ever triggers
// the same enqueue a person could, so it adds no new authority.
//
// The debounce is a true quiet-period one, with no max-wait: while the head keeps
// advancing (steady commits), the rebuild is intentionally postponed until edits
// settle, so it never builds mid-burst. A project under continuous change thus
// defers its auto-rebuild indefinitely — the correct behavior for a preview
// convenience, not a bug.
export function BuildTrigger({
  projectID,
  onBuildStarted,
}: {
  projectID: number;
  onBuildStarted: (job: BuildJob) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [autoRebuild, setAutoRebuild] = useState(false);
  const [autoStatus, setAutoStatus] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  // onBuildStarted is captured by the auto-rebuild effect; keep a ref so the
  // effect doesn't re-subscribe (and reset its baseline) on every parent render.
  const onStarted = useRef(onBuildStarted);
  onStarted.current = onBuildStarted;

  // The head revision auto-rebuild last saw, and the newest one known to have a
  // build enqueued. Refs, because a manual build counts too: it must stop
  // auto-rebuild from building the same revision again.
  const lastSeen = useRef<number | null>(null);
  const lastBuilt = useRef<number | null>(null);
  // The build request not answered yet, if any. Whether it covers a revision is
  // unknown until then, so auto-rebuild waits for it rather than send its own.
  const inFlight = useRef<Promise<string | null> | null>(null);

  // Enqueues a build of the current head. Resolves to null once it is enqueued,
  // or to the reason it wasn't.
  const runBuild = useCallback((): Promise<string | null> => {
    // Forge freezes the head as it is when the request arrives, so a build that
    // is accepted covers at least the revision seen before sending it.
    const covers = lastSeen.current;
    const enqueue = async () => {
      setBusy(true);
      setError(null);
      try {
        const job = await triggerDeploy(projectID);
        lastBuilt.current = covers;
        onStarted.current(job);
        return null;
      } catch (e) {
        const reason = describeError(e);
        setError(reason);
        return reason;
      } finally {
        inFlight.current = null;
        setBusy(false);
      }
    };
    inFlight.current = enqueue();
    return inFlight.current;
  }, [projectID]);

  // Auto-rebuild: poll the head revision; when it advances (a committed edit),
  // debounce, then rebuild. Baseline is the head at enable-time, so turning it on
  // doesn't rebuild what's already current — only genuine subsequent changes.
  useEffect(() => {
    if (!autoRebuild) {
      setAutoStatus(null);
      return;
    }
    let active = true;
    let pollTimer: ReturnType<typeof setTimeout> | undefined;
    let buildTimer: ReturnType<typeof setTimeout> | undefined;
    let initialized = false;

    // Builds head after waitMS, unless a newer revision replaces it first. If the
    // build can't be enqueued, tries again after retryMS: the poll only reacts to
    // a new head, so nothing else would build this one.
    const scheduleBuild = (head: number, waitMS: number, retryMS: number) => {
      if (buildTimer) clearTimeout(buildTimer);
      buildTimer = setTimeout(async () => {
        await inFlight.current;
        // While waiting, a newer revision may have taken over: it has its own
        // build scheduled, and its own status.
        if (!active || head !== lastSeen.current) return;
        const built = `Watching for changes (last built r${head})…`;
        if (head === lastBuilt.current) {
          setAutoStatus(built);
          return;
        }
        setAutoStatus(`Rebuilding r${head}…`);
        const failure = await runBuild();
        if (!active || head !== lastSeen.current) return;
        if (failure === null) {
          setAutoStatus(built);
          return;
        }
        setAutoStatus(`Couldn't start the build of r${head}: ${failure}. Retrying…`);
        scheduleBuild(head, retryMS, Math.min(retryMS * 2, RETRY_MAX_MS));
      }, waitMS);
    };

    const poll = () => {
      getProject(projectID)
        .then((p) => {
          if (!active) return;
          setError(null); // a successful poll clears a prior transient error
          const head = p.head_revision_id ?? null;
          if (!initialized) {
            initialized = true;
            lastSeen.current = head;
            lastBuilt.current = head; // don't rebuild the revision that's already current
            setAutoStatus("Watching for changes…");
          } else if (head != null && head !== lastSeen.current) {
            lastSeen.current = head;
            setAutoStatus(`Change detected (r${head}) — rebuilding when it settles…`);
            scheduleBuild(head, DEBOUNCE_MS, RETRY_MS);
          }
          pollTimer = setTimeout(poll, POLL_MS);
        })
        .catch((e) => {
          if (!active) return;
          setError(describeError(e));
          pollTimer = setTimeout(poll, POLL_MS * 2);
        });
    };
    poll();
    return () => {
      active = false;
      if (pollTimer) clearTimeout(pollTimer);
      if (buildTimer) clearTimeout(buildTimer);
    };
  }, [projectID, autoRebuild, runBuild]);

  return (
    <div className="build-trigger">
      <button type="button" onClick={() => void runBuild()} disabled={busy}>
        Build current revision
      </button>
      <label className="auto-rebuild">
        <input type="checkbox" checked={autoRebuild} onChange={(e) => setAutoRebuild(e.target.checked)} />
        Auto-rebuild on changes
      </label>
      {autoRebuild && autoStatus && (
        <span className="muted auto-status" aria-live="polite">
          {autoStatus}
        </span>
      )}
      {error && (
        <p role="alert" className="error">
          {error}
        </p>
      )}
    </div>
  );
}
