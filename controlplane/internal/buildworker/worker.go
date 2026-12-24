// Package buildworker drives the asynchronous Cloud-build queue (#103): it
// claims queued build jobs, assembles the frozen revision's source, submits it
// to Gombit Cloud, and reflects the Cloud build's state onto the job until it
// settles. It is the out-of-band half of Deploy — the HTTP layer only enqueues —
// so no request performs the toolchain-heavy source assembly (D8), and Cloud,
// not Forge, executes the build (ADR-005 D2).
//
// The worker authenticates to Cloud as Forge's own service principal (the
// injected Cloud client carries that token); it never forwards the initiating
// user's identity, so Cloud attributes the actor to the service, never an
// impersonated human. It depends only on narrow interfaces (job store, revision
// resolver, source assembler, Cloud client), so claim→submit→track→mark is
// unit-tested with fakes and no database, real toolchain, or real Cloud.
package buildworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gombit-dev/gombit-forge/controlplane/internal/cloudbuild"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/cloudclient"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/joblease"
	"github.com/gombit-dev/gombit-forge/internal/spec"
)

// Jobs is the subset of cloudbuild.Service the worker drives.
type Jobs interface {
	Claim(ctx context.Context) (cloudbuild.BuildJob, bool, error)
	SetCloudBuild(ctx context.Context, jobID uint, cloudBuildID string) error
	ReflectCloudStatus(ctx context.Context, jobID uint, cloudStatus string) error
	MarkSucceeded(ctx context.Context, jobID uint, cloudStatus, artifactDigest string) error
	MarkFailed(ctx context.Context, jobID uint, cloudStatus, sanitized string) error
	// Renew extends the lease of the job being worked; ExpireAbandoned fails
	// running jobs whose lease lapsed before Cloud had their source
	// (internal/joblease). Claim hands out the others again.
	Renew(ctx context.Context, jobID uint) error
	ExpireAbandoned(ctx context.Context) (int64, error)
}

// Revisions resolves a frozen revision's spec (and an opaque provenance ref) by
// id, so the worker builds the exact revision the job froze at enqueue.
// projectspec.Source satisfies it.
type Revisions interface {
	RevisionSpec(ctx context.Context, revisionID uint) (*spec.ProjectSpec, string, error)
}

// Assembler turns a resolved spec into a source `.tar.gz` written to w — the
// Cloud build's input (compiler.BuildApplicationSource + compiler.WriteTarGz).
type Assembler interface {
	AssembleTarGz(ctx context.Context, sp *spec.ProjectSpec, cloudProjectID, revisionRef string, w io.Writer) error
}

// Cloud is the Gombit Cloud build API — the injected client abstraction.
// *cloudclient.Client satisfies it; a test injects a fake. The client carries
// Forge's service-principal token.
type Cloud interface {
	CreateBuild(ctx context.Context, cloudProjectID, sourceCommit string) (cloudclient.Build, error)
	UploadSource(ctx context.Context, cloudProjectID, buildID string, archive io.Reader) error
	GetBuild(ctx context.Context, cloudProjectID, buildID string) (cloudclient.Build, error)
}

// Stored failure reasons. Deliberately generic categories, not the raw error: a
// toolchain or transport error can carry filesystem paths or token material, and
// the job's Error is user-visible via the polling route. The detailed error is
// logged, never stored.
const (
	failLoadRevision = "could not load the revision to build"
	failAssemble     = "source assembly failed"
	failSubmit       = "submitting the build to Gombit Cloud failed"
	failTrack        = "tracking the Cloud build failed"
	failCloudBuild   = "the Gombit Cloud build did not succeed"
)

// cloudTerminal reports whether a Cloud build status is terminal (Cloud's §22
// build state machine). "succeeded" is the only success; the rest are failures.
//
// This set is a cross-service coupling: it must track Cloud's terminal statuses.
// A Cloud-side terminal status not listed here reads as non-terminal and is only
// caught by giveUpAfter — i.e. it surfaces as an hour's wait rather than an
// obvious error — so keep this in sync with gombit-cloud's build states.
func cloudTerminal(status string) bool {
	switch status {
	case "succeeded", "failed", "cancelled", "timed_out":
		return true
	default:
		return false
	}
}

// maxTrackBackoff caps the wait between status polls while Cloud keeps failing
// to answer.
const maxTrackBackoff = 30 * time.Second

// maxRefusedPolls is how many status polls in a row Cloud may answer with a 401
// or 403 before the job fails. With the default poll interval and the backoff
// that is about 45 seconds.
const maxRefusedPolls = 5

// refusedTrackError reports whether Cloud refused Forge's credentials for a
// status poll. One refusal isn't proof they are bad: Cloud also answers 401 or
// 403 when its own token or membership lookup fails.
func refusedTrackError(err error) bool {
	var ce *cloudclient.Error
	return errors.As(err, &ce) && (ce.Status == http.StatusUnauthorized || ce.Status == http.StatusForbidden)
}

// permanentTrackError reports whether a failed status poll is an answer that
// asking again won't change, such as a build that is gone: a 4xx other than a
// refusal, a request timeout or a rate limit. Anything else (a network error, a
// 5xx) says nothing about the build, which keeps running on Cloud.
func permanentTrackError(err error) bool {
	var ce *cloudclient.Error
	return errors.As(err, &ce) && ce.Status >= 400 && ce.Status < 500 && !refusedTrackError(err) &&
		ce.Status != http.StatusRequestTimeout && ce.Status != http.StatusTooManyRequests
}

// Worker claims and processes Cloud-build jobs.
type Worker struct {
	jobs         Jobs
	revs         Revisions
	asm          Assembler
	cloud        Cloud
	poll         time.Duration // idle-queue poll interval
	trackPoll    time.Duration // Cloud-build status poll interval
	trackTimeout time.Duration // how long to follow a build before other jobs get a turn
	giveUpAfter  time.Duration // age at which a job whose build won't settle fails
	trackRequest time.Duration // time limit for one Cloud-build status request
	renewEvery   time.Duration // lease renewal interval while a job is worked
	log          *slog.Logger
}

// Options configure a Worker's timing. Zero values fall back to sane defaults.
type Options struct {
	Poll      time.Duration
	TrackPoll time.Duration
	// TrackTimeout is how long the worker follows one build before it leaves it
	// to be claimed again, so that a build that won't settle doesn't hold up the
	// queue. GiveUpAfter is the age of the job, since it was requested, from which
	// such a build fails the job instead. Cloud limits a build to 15 minutes, but
	// one Cloud itself lost never settles.
	TrackTimeout time.Duration
	GiveUpAfter  time.Duration
	// TrackRequestTimeout bounds one status poll. The Cloud client's own timeout
	// is sized for source uploads, too long to notice a stalled poll.
	TrackRequestTimeout time.Duration
	// RenewEvery is how often the lease of the job being worked is renewed.
	RenewEvery time.Duration
}

// New builds a worker. A zero Poll defaults to 5s, TrackPoll to 3s, TrackTimeout
// to 20m, GiveUpAfter to 1h, TrackRequestTimeout to 30s; a nil logger uses
// slog.Default.
func New(jobs Jobs, revs Revisions, asm Assembler, cloud Cloud, opts Options, log *slog.Logger) *Worker {
	if opts.Poll <= 0 {
		opts.Poll = 5 * time.Second
	}
	if opts.TrackPoll <= 0 {
		opts.TrackPoll = 3 * time.Second
	}
	if opts.TrackTimeout <= 0 {
		opts.TrackTimeout = 20 * time.Minute
	}
	if opts.GiveUpAfter <= 0 {
		opts.GiveUpAfter = time.Hour
	}
	if opts.TrackRequestTimeout <= 0 {
		opts.TrackRequestTimeout = 30 * time.Second
	}
	if opts.RenewEvery <= 0 {
		opts.RenewEvery = joblease.DefaultRenewEvery
	}
	if log == nil {
		log = slog.Default()
	}
	return &Worker{jobs: jobs, revs: revs, asm: asm, cloud: cloud, poll: opts.Poll, trackPoll: opts.TrackPoll,
		trackTimeout: opts.TrackTimeout, giveUpAfter: opts.GiveUpAfter, trackRequest: opts.TrackRequestTimeout, renewEvery: opts.RenewEvery, log: log}
}

// RunOnce claims at most one job and processes it, reporting whether it did any
// work. A claim error is returned (Run logs and backs off); a job that fails to
// build is recorded as failed and counts as work done, not an error.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	job, ok, err := w.jobs.Claim(ctx)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	// Hold the job's lease while working it, so the queue can tell this job
	// from one whose worker is gone. The lease stops before the outcome is
	// written (process returns after it).
	stop := joblease.Keep(ctx, w.renewEvery, func(c context.Context) error { return w.jobs.Renew(c, job.ID) },
		func(err error) {
			w.log.Error("buildworker: renewing the job lease failed", "job", job.ID, "error", err)
		})
	defer stop()
	w.process(ctx, job)
	return true, nil
}

func (w *Worker) process(ctx context.Context, job cloudbuild.BuildJob) {
	if job.InCloud() {
		w.follow(ctx, job) // another worker submitted it and stopped
		return
	}
	sp, ref, err := w.revs.RevisionSpec(ctx, job.RevisionID)
	if err != nil {
		w.fail(ctx, job, "", failLoadRevision, "load revision", err)
		return
	}

	// Assemble the frozen revision's source into an in-memory archive. A project
	// source tree is small (BuildApplicationSource already holds it in memory), and
	// buffering keeps assembly and submission as distinct, cleanly-attributed steps.
	var archive bytes.Buffer
	if err := w.asm.AssembleTarGz(ctx, sp, job.CloudProjectID, ref, &archive); err != nil {
		w.fail(ctx, job, "", failAssemble, "assemble source", err)
		return
	}

	// Create the Cloud build, then upload the source to start it. source_commit is
	// the revision's provenance ref (opaque to Cloud).
	build, err := w.cloud.CreateBuild(ctx, job.CloudProjectID, ref)
	if err != nil {
		w.fail(ctx, job, "", failSubmit, "create build", err)
		return
	}
	// Record the Cloud build id before uploading, so a crash mid-upload still
	// leaves a pointer to the build. Best-effort — a running job accepts it.
	if err := w.jobs.SetCloudBuild(ctx, job.ID, build.ID); err != nil {
		w.log.Error("buildworker: recording the cloud build id failed", "job", job.ID, "cloud_build", build.ID, "error", err)
	}
	job.CloudBuildID = build.ID
	if err := w.cloud.UploadSource(ctx, job.CloudProjectID, build.ID, &archive); err != nil {
		w.fail(ctx, job, build.Status, failSubmit, "upload source", err)
		return
	}

	// Cloud has the source, so from here the build runs without us. Recording a
	// status says so (InCloud); it must land even if we are shutting down.
	if err := w.reflect(ctx, &job, build.Status); err != nil {
		w.log.Error("buildworker: reflecting cloud status failed", "job", job.ID, "status", build.Status, "error", err)
	}
	w.follow(ctx, job)
}

// follow polls the job's Cloud build to a terminal state and records it. If the
// worker is stopped first, or the build doesn't settle within trackTimeout, the
// job stays running: the build goes on without us, and once the lease lapses the
// job is claimed again and followed from there. Only a job older than giveUpAfter
// fails because its build didn't settle.
func (w *Worker) follow(ctx context.Context, job cloudbuild.BuildJob) {
	final, err := w.track(ctx, &job)
	if ctx.Err() != nil && !cloudTerminal(final.Status) {
		w.log.Info("buildworker: stopped while following a cloud build; the next worker resumes it",
			"job", job.ID, "cloud_build", job.CloudBuildID)
		return
	}
	if errors.Is(err, errUnsettled) && time.Since(job.CreatedAt) < w.giveUpAfter {
		w.log.Warn("buildworker: the cloud build has not settled; following it again later",
			"job", job.ID, "cloud_build", job.CloudBuildID, "error", err)
		return
	}
	if err != nil {
		w.fail(ctx, job, final.Status, failTrack, "track build", err)
		return
	}
	if final.Status == "succeeded" {
		// Cloud records the digest before it reports success, so the poll that saw
		// the success carries it.
		w.succeed(ctx, job, final.Status, final.ArtifactDigest)
		return
	}
	w.fail(ctx, job, final.Status, failCloudBuild, "cloud build", fmt.Errorf("cloud build ended in %q", final.Status))
}

// errUnsettled is track's error for a build that reached no terminal state within
// trackTimeout.
var errUnsettled = errors.New("the cloud build did not settle")

// reflect records a Cloud status on the job, stored and in hand. The write is
// detached from ctx (recordCtx).
func (w *Worker) reflect(ctx context.Context, job *cloudbuild.BuildJob, status string) error {
	rc, cancel := w.recordCtx(ctx)
	defer cancel()
	if err := w.jobs.ReflectCloudStatus(rc, job.ID, status); err != nil {
		return err
	}
	job.CloudStatus = status
	return nil
}

// track polls the job's Cloud build until it reaches a terminal state (or
// ctx/timeout), reflecting each observed status onto the job. It returns the last
// build state seen, which starts as the job's. A poll that fails without an
// answer about the build is retried, with the wait doubling up to
// maxTrackBackoff, until the timeout; refused credentials are retried up to
// maxRefusedPolls.
func (w *Worker) track(ctx context.Context, job *cloudbuild.BuildJob) (cloudclient.Build, error) {
	deadline := time.Now().Add(w.trackTimeout)
	wait := w.trackPoll
	refused := 0 // refusals in a row

	last := cloudclient.Build{Status: job.CloudStatus}
	for {
		b, err := w.getBuild(ctx, job.CloudProjectID, job.CloudBuildID)
		if refusedTrackError(err) {
			refused++
		} else {
			refused = 0
		}
		switch {
		case err == nil:
			if b.Status != job.CloudStatus {
				if err := w.reflect(ctx, job, b.Status); err != nil {
					w.log.Error("buildworker: reflecting cloud status failed", "job", job.ID, "status", b.Status, "error", err)
				}
			}
			last, wait = b, w.trackPoll
			if cloudTerminal(b.Status) {
				return b, nil
			}
		case ctx.Err() != nil:
			return last, ctx.Err()
		case permanentTrackError(err), refused >= maxRefusedPolls:
			return last, err
		default:
			w.log.Warn("buildworker: polling the cloud build failed; retrying",
				"job", job.ID, "cloud_build", job.CloudBuildID, "retry_in", wait, "error", err)
		}
		if time.Now().After(deadline) {
			return last, errors.Join(fmt.Errorf("%w within %s", errUnsettled, w.trackTimeout), err)
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(wait):
		}
		if err != nil {
			wait = max(w.trackPoll, min(2*wait, maxTrackBackoff))
		}
	}
}

// getBuild is one status poll, bounded by trackRequest.
func (w *Worker) getBuild(ctx context.Context, cloudProjectID, cloudBuildID string) (cloudclient.Build, error) {
	ctx, cancel := context.WithTimeout(ctx, w.trackRequest)
	defer cancel()
	return w.cloud.GetBuild(ctx, cloudProjectID, cloudBuildID)
}

// succeed records a successful build. The write is detached from the job's ctx
// (recordCtx) so a shutdown mid-track still lands a terminal state a poller sees.
func (w *Worker) succeed(ctx context.Context, job cloudbuild.BuildJob, cloudStatus, artifactDigest string) {
	rc, cancel := w.recordCtx(ctx)
	defer cancel()
	if err := w.jobs.MarkSucceeded(rc, job.ID, cloudStatus, artifactDigest); err != nil {
		w.log.Error("buildworker: build succeeded but recording it failed", "job", job.ID, "error", err)
	}
}

// fail logs the detailed error and records the sanitized category (plus the last
// Cloud status, if any) on the job.
func (w *Worker) fail(ctx context.Context, job cloudbuild.BuildJob, cloudStatus, stored, stage string, err error) {
	w.log.Error("buildworker: build job failed", "job", job.ID, "stage", stage, "error", err)
	rc, cancel := w.recordCtx(ctx)
	defer cancel()
	if e := w.jobs.MarkFailed(rc, job.ID, cloudStatus, stored); e != nil {
		w.log.Error("buildworker: recording a failed job failed", "job", job.ID, "error", e)
	}
}

// recordCtx detaches a write from the job's context: if the worker is shutting
// down and ctx is cancelled mid-job, what it knows about the job must still land,
// or the job says running until its lease lapses.
func (w *Worker) recordCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

// expireAbandoned fails the jobs whose worker is gone and that no worker can
// resume, so they do not stay running forever.
func (w *Worker) expireAbandoned(ctx context.Context) {
	n, err := w.jobs.ExpireAbandoned(ctx)
	if err != nil {
		w.log.Error("buildworker: expiring abandoned jobs failed", "error", err)
		return
	}
	if n > 0 {
		w.log.Warn("buildworker: failed jobs whose worker stopped before they finished", "count", n)
	}
}

// Run drains and then polls the queue until ctx is cancelled. On each tick it
// claims jobs until the queue is empty, so a backlog is worked without waiting a
// full poll interval between jobs.
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.poll)
	defer ticker.Stop()
	for {
		w.expireAbandoned(ctx)
		for {
			did, err := w.RunOnce(ctx)
			if err != nil {
				w.log.Error("buildworker: claiming a job failed", "error", err)
				break
			}
			if !did {
				break
			}
			if ctx.Err() != nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
