package buildworker

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/gombit-dev/gombit-forge/controlplane/internal/cloudbuild"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/cloudclient"
	"github.com/gombit-dev/gombit-forge/internal/spec"
)

type terminal struct {
	status string
	reason string
	digest string
}

type fakeJobs struct {
	job       cloudbuild.BuildJob
	claimed   bool
	cloudID   string
	reflected []string
	succeeded *terminal
	failed    *terminal
	renewals  int
}

func (f *fakeJobs) Claim(context.Context) (cloudbuild.BuildJob, bool, error) {
	if f.claimed {
		return cloudbuild.BuildJob{}, false, nil
	}
	f.claimed = true
	return f.job, true, nil
}
func (f *fakeJobs) SetCloudBuild(_ context.Context, _ uint, id string) error {
	f.cloudID, f.job.CloudBuildID = id, id
	return nil
}
func (f *fakeJobs) ReflectCloudStatus(ctx context.Context, _ uint, s string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.reflected = append(f.reflected, s)
	f.job.CloudStatus = s
	return nil
}
func (f *fakeJobs) MarkSucceeded(_ context.Context, _ uint, status, digest string) error {
	f.succeeded = &terminal{status: status, digest: digest}
	return nil
}
func (f *fakeJobs) Renew(context.Context, uint) error {
	f.renewals++
	return nil
}
func (f *fakeJobs) ExpireAbandoned(context.Context) (int64, error) { return 0, nil }
func (f *fakeJobs) MarkFailed(_ context.Context, _ uint, status, reason string) error {
	f.failed = &terminal{status: status, reason: reason}
	return nil
}

type fakeRevs struct{ err error }

func (f fakeRevs) RevisionSpec(context.Context, uint) (*spec.ProjectSpec, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	return &spec.ProjectSpec{}, "rev-abc", nil
}

type fakeAsm struct{ err error }

func (f fakeAsm) AssembleTarGz(_ context.Context, _ *spec.ProjectSpec, _, _ string, w io.Writer) error {
	if f.err != nil {
		return f.err
	}
	_, err := io.WriteString(w, "tar-gz")
	return err
}

type fakeCloud struct {
	createErr error
	statuses  []string // returned by GetBuild in sequence; the last repeats
	digest    string
	idx       int
	creates   int
	uploads   int
	// getErrs fails GetBuild calls by their 0-based position; the statuses are
	// served by the calls that succeed.
	getErrs map[int]error
	gets    int
	// hang makes the first GetBuild block until its context ends.
	hang bool
	// onUpload and onGet, when set, run inside the call (onGet with its 0-based
	// position).
	onUpload func()
	onGet    func(n int)
}

func (f *fakeCloud) CreateBuild(context.Context, string, string) (cloudclient.Build, error) {
	f.creates++
	if f.createErr != nil {
		return cloudclient.Build{}, f.createErr
	}
	return cloudclient.Build{ID: "bld_1", Status: "queued"}, nil
}
func (f *fakeCloud) UploadSource(_ context.Context, _, _ string, r io.Reader) error {
	f.uploads++
	_, _ = io.Copy(io.Discard, r)
	if f.onUpload != nil {
		f.onUpload()
	}
	return nil
}
func (f *fakeCloud) GetBuild(ctx context.Context, _, _ string) (cloudclient.Build, error) {
	n := f.gets
	f.gets++
	if f.onGet != nil {
		f.onGet(n)
	}
	if f.hang && n == 0 {
		<-ctx.Done()
		return cloudclient.Build{}, ctx.Err()
	}
	if err := f.getErrs[n]; err != nil {
		return cloudclient.Build{}, err
	}
	s := f.statuses[min(f.idx, len(f.statuses)-1)]
	f.idx++
	digest := ""
	if s == "succeeded" {
		digest = f.digest
	}
	return cloudclient.Build{ID: "bld_1", Status: s, ArtifactDigest: digest}, nil
}

func fastWorker(jobs Jobs, revs Revisions, asm Assembler, cloud Cloud) *Worker {
	return New(jobs, revs, asm, cloud, Options{Poll: time.Millisecond, TrackPoll: time.Millisecond, TrackTimeout: 5 * time.Second}, nil)
}

func TestWorkerHappyPath(t *testing.T) {
	jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, RevisionID: 42, CloudProjectID: "prj_cloud"}}
	cloud := &fakeCloud{statuses: []string{"building", "succeeded"}, digest: "sha256:cafe"}
	w := fastWorker(jobs, fakeRevs{}, fakeAsm{}, cloud)

	did, err := w.RunOnce(context.Background())
	if err != nil || !did {
		t.Fatalf("RunOnce = %v, %v", did, err)
	}
	if jobs.cloudID != "bld_1" {
		t.Fatalf("cloud build id not recorded: %q", jobs.cloudID)
	}
	if cloud.uploads != 1 {
		t.Fatalf("uploads = %d, want 1", cloud.uploads)
	}
	if jobs.succeeded == nil || jobs.succeeded.status != "succeeded" || jobs.succeeded.digest != "sha256:cafe" {
		t.Fatalf("succeeded = %+v", jobs.succeeded)
	}
	// The status at upload and then Cloud's transitions were reflected onto the job.
	if !slices.Equal(jobs.reflected, []string{"queued", "building", "succeeded"}) {
		t.Fatalf("reflected = %v", jobs.reflected)
	}
	if jobs.failed != nil {
		t.Fatalf("job also marked failed: %+v", jobs.failed)
	}
}

func TestWorkerCloudBuildFailed(t *testing.T) {
	jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud"}}
	cloud := &fakeCloud{statuses: []string{"building", "failed"}}
	w := fastWorker(jobs, fakeRevs{}, fakeAsm{}, cloud)

	if _, err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if jobs.failed == nil || jobs.failed.status != "failed" || jobs.failed.reason != failCloudBuild {
		t.Fatalf("failed = %+v, want cloud-build failure", jobs.failed)
	}
	if jobs.succeeded != nil {
		t.Fatal("a failed cloud build must not be marked succeeded")
	}
}

func TestWorkerAssemblyFailure(t *testing.T) {
	jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud"}}
	cloud := &fakeCloud{statuses: []string{"succeeded"}}
	w := fastWorker(jobs, fakeRevs{}, fakeAsm{err: errors.New("scaffold blew up")}, cloud)

	if _, err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Assembly failed before any Cloud call: recorded failure, no build created.
	if jobs.failed == nil || jobs.failed.reason != failAssemble {
		t.Fatalf("failed = %+v, want assembly failure", jobs.failed)
	}
	if jobs.cloudID != "" || cloud.uploads != 0 {
		t.Fatalf("should not have touched Cloud: cloudID=%q uploads=%d", jobs.cloudID, cloud.uploads)
	}
}

func TestWorkerCreateBuildFailure(t *testing.T) {
	jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud"}}
	cloud := &fakeCloud{createErr: errors.New("cloud down"), statuses: []string{"queued"}}
	w := fastWorker(jobs, fakeRevs{}, fakeAsm{}, cloud)

	if _, err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if jobs.failed == nil || jobs.failed.reason != failSubmit {
		t.Fatalf("failed = %+v, want submit failure", jobs.failed)
	}
}

func TestWorkerEmptyQueue(t *testing.T) {
	jobs := &fakeJobs{claimed: true} // nothing to claim
	w := fastWorker(jobs, fakeRevs{}, fakeAsm{}, &fakeCloud{statuses: []string{"queued"}})
	did, err := w.RunOnce(context.Background())
	if err != nil || did {
		t.Fatalf("RunOnce on empty queue = %v, %v, want false, nil", did, err)
	}
}

// TestWorkerKeepsTrackingAfterTransientErrors: a status poll that fails without
// saying anything about the build is retried, and the job ends in the build's
// real terminal state (#211).
func TestWorkerKeepsTrackingAfterTransientErrors(t *testing.T) {
	blip := errors.New("read tcp: connection reset by peer")
	cloudErr := func(status int) error { return &cloudclient.Error{Status: status, Code: "unexpected"} }
	for name, errs := range map[string]map[int]error{
		"network error on the first poll": {0: blip},
		"network error mid-build":         {1: blip},
		"several in a row":                {1: blip, 2: cloudErr(503), 3: cloudErr(502), 4: blip},
		"rate limited":                    {1: cloudErr(429)},
		"token refused once":              {1: cloudErr(401)},
		"permission refused once":         {1: cloudErr(403)},
		"refusals that don't add up":      {0: cloudErr(401), 1: cloudErr(403), 2: cloudErr(401), 3: cloudErr(401), 4: blip, 5: cloudErr(401)},
		"after the build succeeded":       {2: blip},
	} {
		t.Run(name, func(t *testing.T) {
			jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud"}}
			cloud := &fakeCloud{statuses: []string{"building", "succeeded"}, digest: "sha256:cafe", getErrs: errs}
			if _, err := fastWorker(jobs, fakeRevs{}, fakeAsm{}, cloud).RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if jobs.failed != nil || jobs.succeeded == nil || jobs.succeeded.digest != "sha256:cafe" {
				t.Fatalf("failed = %+v, succeeded = %+v; want succeeded with the digest", jobs.failed, jobs.succeeded)
			}
		})
	}
}

// TestWorkerAbandonsAStalledPoll: a status request that never answers is cut off
// and retried, rather than holding the worker for the client's own timeout.
func TestWorkerAbandonsAStalledPoll(t *testing.T) {
	jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud"}}
	cloud := &fakeCloud{statuses: []string{"succeeded"}, hang: true}
	w := New(jobs, fakeRevs{}, fakeAsm{}, cloud, Options{TrackPoll: time.Millisecond, TrackTimeout: 5 * time.Second,
		TrackRequestTimeout: 10 * time.Millisecond}, nil)
	if _, err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if jobs.succeeded == nil {
		t.Fatalf("failed = %+v, want succeeded", jobs.failed)
	}
}

// TestWorkerStopsTrackingOnPermanentError: a build that is gone fails the job at
// once, and credentials Cloud keeps refusing fail it after maxRefusedPolls.
func TestWorkerStopsTrackingOnPermanentError(t *testing.T) {
	for status, polls := range map[int]int{404: 1, 401: maxRefusedPolls, 403: maxRefusedPolls} {
		errs := map[int]error{}
		for i := range 100 {
			errs[i+1] = &cloudclient.Error{Status: status}
		}
		jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud"}}
		cloud := &fakeCloud{statuses: []string{"building", "succeeded"}, getErrs: errs}
		if _, err := fastWorker(jobs, fakeRevs{}, fakeAsm{}, cloud).RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if jobs.failed == nil || jobs.failed.reason != failTrack || jobs.failed.status != "building" || cloud.gets != 1+polls {
			t.Errorf("%d: failed = %+v after %d polls, want a tracking failure after %d", status, jobs.failed, cloud.gets, 1+polls)
		}
	}
}

// TestWorkerResumesABuildItStoppedFollowing: a worker shut down once Cloud has the
// source leaves the job running, and the next one follows the same build to its
// end instead of submitting another (#254).
func TestWorkerResumesABuildItStoppedFollowing(t *testing.T) {
	for name, stopAt := range map[string]func(*fakeCloud, func()){
		"stopped as the upload ends": func(c *fakeCloud, stop func()) { c.onUpload = stop },
		"stopped mid-build": func(c *fakeCloud, stop func()) {
			c.onGet = func(n int) {
				if n == 1 {
					stop()
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Old enough to be given up on: being stopped is no reason to.
			jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud", CreatedAt: time.Now().Add(-48 * time.Hour)}}
			cloud := &fakeCloud{statuses: []string{"building", "building", "building", "succeeded"}, digest: "sha256:cafe"}
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			stopAt(cloud, stop)
			if _, err := fastWorker(jobs, fakeRevs{}, fakeAsm{}, cloud).RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
			if jobs.failed != nil || jobs.succeeded != nil {
				t.Fatalf("after the shutdown: failed = %+v, succeeded = %+v; want the job still running", jobs.failed, jobs.succeeded)
			}
			if !jobs.job.InCloud() {
				t.Fatalf("job = %+v, want it recorded as in Cloud", jobs.job)
			}

			jobs.claimed = false
			if _, err := fastWorker(jobs, fakeRevs{}, fakeAsm{}, cloud).RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if jobs.failed != nil || jobs.succeeded == nil || jobs.succeeded.digest != "sha256:cafe" {
				t.Fatalf("failed = %+v, succeeded = %+v; want succeeded with the digest", jobs.failed, jobs.succeeded)
			}
			if cloud.creates != 1 || cloud.uploads != 1 {
				t.Errorf("creates = %d, uploads = %d; want the one build followed", cloud.creates, cloud.uploads)
			}
		})
	}
}

// TestWorkerStoppedBeforeAnAnswerLeavesAFinishedBuild: a job can already show a
// terminal Cloud status, when its worker stopped between storing that and the
// outcome. Stopping the next worker before Cloud answers doesn't fail it either.
func TestWorkerStoppedBeforeAnAnswerLeavesAFinishedBuild(t *testing.T) {
	jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud", CloudBuildID: "bld_1", CloudStatus: "succeeded"}}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	cloud := &fakeCloud{statuses: []string{"succeeded"}, digest: "sha256:cafe", hang: true, onGet: func(int) { stop() }}
	if _, err := fastWorker(jobs, fakeRevs{}, fakeAsm{}, cloud).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if jobs.failed != nil || jobs.succeeded != nil {
		t.Fatalf("failed = %+v, succeeded = %+v; want the job still running", jobs.failed, jobs.succeeded)
	}
}

// TestWorkerLeavesABuildThatHasNotSettled: a build still going at the track timeout
// is left for a later claim, until its job is too old (#254).
func TestWorkerLeavesABuildThatHasNotSettled(t *testing.T) {
	for age, gaveUp := range map[time.Duration]bool{0: false, 2 * time.Hour: true} {
		jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud", CreatedAt: time.Now().Add(-age)}}
		cloud := &fakeCloud{statuses: []string{"building"}}
		w := New(jobs, fakeRevs{}, fakeAsm{}, cloud, Options{TrackPoll: time.Millisecond, TrackTimeout: 20 * time.Millisecond}, nil)
		if _, err := w.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if (jobs.failed != nil) != gaveUp || jobs.succeeded != nil {
			t.Errorf("job requested %s ago: failed = %+v, succeeded = %+v; want given up = %v", age, jobs.failed, jobs.succeeded, gaveUp)
		}
		if gaveUp && jobs.failed != nil && (jobs.failed.reason != failTrack || jobs.failed.status != "building") {
			t.Errorf("failed = %+v, want a tracking failure that keeps the last status", jobs.failed)
		}
	}
}

// TestWorkerGivesUpOnALastingOutage: retries stop at the track timeout, backing
// off on the way, and fail a job that is old enough.
func TestWorkerGivesUpOnALastingOutage(t *testing.T) {
	errs := map[int]error{}
	for i := range 1000 {
		errs[i] = errors.New("cloud down")
	}
	jobs := &fakeJobs{job: cloudbuild.BuildJob{ID: 1, CloudProjectID: "prj_cloud", CreatedAt: time.Now().Add(-2 * time.Hour)}}
	cloud := &fakeCloud{statuses: []string{"succeeded"}, getErrs: errs}
	w := New(jobs, fakeRevs{}, fakeAsm{}, cloud, Options{TrackPoll: time.Millisecond, TrackTimeout: 100 * time.Millisecond}, nil)
	if _, err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if jobs.failed == nil || jobs.failed.reason != failTrack {
		t.Fatalf("failed = %+v, want a tracking failure", jobs.failed)
	}
	// Waits double from 1ms, so 100ms holds about 8 polls; a fixed 1ms interval
	// would make about 100.
	if cloud.gets < 2 || cloud.gets > 12 {
		t.Errorf("polled %d times in 100ms, want a handful", cloud.gets)
	}
}
