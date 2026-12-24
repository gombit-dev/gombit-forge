package cloudbuild

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/gombit-dev/gombit-forge/controlplane/internal/audit"
	"github.com/gombit-dev/gombit-forge/controlplane/internal/joblease"
)

// ErrNoCloudProject is returned by Enqueue when the project has no Cloud project
// linked (Project.CloudProjectID is empty), so there is nowhere to build. It is a
// caller (precondition) error distinct from a storage failure, so the HTTP layer
// can map it to 409/422 rather than 500.
var ErrNoCloudProject = errors.New("cloudbuild: project is not linked to a Gombit Cloud project")

// Service is the cloud-build-job store: enqueue, claim (for the worker), record
// the Cloud build it drives, reflect Cloud's state, and report terminal outcomes.
type Service struct {
	db    *gorm.DB
	lease time.Duration
	now   func() time.Time
}

// Option configures a Service.
type Option func(*Service)

// WithLease sets how long a claim or renewal holds a job; the default is
// joblease.DefaultLease.
func WithLease(d time.Duration) Option { return func(s *Service) { s.lease = d } }

// WithClock replaces the clock leases are stamped and checked with (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// NewService builds the service over db.
func NewService(db *gorm.DB, opts ...Option) *Service {
	s := &Service{db: db, lease: joblease.DefaultLease, now: time.Now}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *Service) leaseEnd() time.Time { return s.now().UTC().Add(s.lease) }

// Enqueue creates a queued job that freezes revisionID for projectID (of the
// organization orgID), initiated by userID, targeting the Cloud project
// cloudProjectID, and records deploy.triggered in the same transaction. The
// caller (the HTTP handler) resolves and authorizes the project and its head
// revision first, so the job is pinned to what the caller saw, not to whatever
// head becomes when a worker runs it. A blank cloudProjectID is
// ErrNoCloudProject.
func (s *Service) Enqueue(ctx context.Context, orgID, projectID, revisionID, userID uint, cloudProjectID string) (BuildJob, error) {
	if strings.TrimSpace(cloudProjectID) == "" {
		return BuildJob{}, ErrNoCloudProject
	}
	job := BuildJob{
		ProjectID:      projectID,
		RevisionID:     revisionID,
		UserID:         userID,
		CloudProjectID: cloudProjectID,
		Status:         StatusQueued,
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&job).Error; err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			OrganizationID: &orgID,
			ActorUserID:    &userID,
			Action:         audit.ActionDeployTriggered,
			TargetType:     "build_job",
			TargetID:       strconv.FormatUint(uint64(job.ID), 10),
		})
	})
	if err != nil {
		return BuildJob{}, err
	}
	return job, nil
}

// recordTrigger records that userID triggered action on a target Cloud acts on.
// Call it right before the Cloud request, and don't make the request if it
// fails. Cloud's side can't join a database transaction, so recording afterwards
// could leave something deployed with no trail. The event is the trigger, so it
// stands even when Cloud then refuses; the outcome is in Cloud's own audit trail
// (ADR-005).
func (s *Service) recordTrigger(ctx context.Context, action audit.Action, orgID, userID uint, targetType, targetID string) error {
	return audit.Record(ctx, s.db, audit.Event{
		OrganizationID: &orgID,
		ActorUserID:    &userID,
		Action:         action,
		TargetType:     targetType,
		TargetID:       targetID,
	})
}

// Get returns the job by id, or ok=false if there is none.
func (s *Service) Get(ctx context.Context, jobID uint) (BuildJob, bool, error) {
	var job BuildJob
	err := s.db.WithContext(ctx).First(&job, jobID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return BuildJob{}, false, nil
	}
	if err != nil {
		return BuildJob{}, false, err
	}
	return job, true, nil
}

// ListForProject returns a project's build jobs, newest first — the deploy
// history surfaced against the project (§103).
func (s *Service) ListForProject(ctx context.Context, projectID uint) ([]BuildJob, error) {
	var jobs []BuildJob
	err := s.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id DESC").Find(&jobs).Error
	return jobs, err
}

// inCloud matches a job whose source Cloud has: the build runs there whether or
// not a worker follows it, so another worker can pick the job up where it is.
// (The worker records cloud_status only once the source is uploaded.)
const inCloud = "(COALESCE(cloud_build_id, '') <> '' AND COALESCE(cloud_status, '') <> '')"

// Claim atomically takes a job and marks it running, returning ok=false when
// there is none: a queued one, or one whose worker stopped following its Cloud
// build (InCloud, with a lapsed lease). The job untouched the longest goes first,
// so a build that never settles takes turns with the queue instead of blocking
// it. The row is locked FOR UPDATE SKIP LOCKED, so concurrent workers never claim
// the same job and never block on one another.
func (s *Service) Claim(ctx context.Context) (BuildJob, bool, error) {
	var job BuildJob
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status = ? OR (status = ? AND (lease_expires_at IS NULL OR lease_expires_at < ?) AND "+inCloud+")",
				StatusQueued, StatusRunning, s.now().UTC()).
			Order("updated_at, id").
			First(&job)
		if res.Error != nil {
			return res.Error
		}
		end := s.leaseEnd()
		job.Status, job.LeaseExpiresAt = StatusRunning, &end
		return tx.Model(&job).Updates(map[string]any{"status": StatusRunning, "lease_expires_at": end}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return BuildJob{}, false, nil
	}
	if err != nil {
		return BuildJob{}, false, err
	}
	return job, true, nil
}

// SetCloudBuild records the Cloud build id a worker created for a running job, so
// a crash after create-build can still find the build (and the reflected state
// has something to point at). Valid only on a running job.
func (s *Service) SetCloudBuild(ctx context.Context, jobID uint, cloudBuildID string) error {
	return s.updateRunning(ctx, jobID, map[string]any{"cloud_build_id": cloudBuildID})
}

// ReflectCloudStatus records the latest Cloud build state the worker observed on
// a running job — how the control plane mirrors Cloud's transitions without
// owning them. Record one only once Cloud has the source: from then on the job is
// resumed rather than failed if its worker stops (InCloud). Valid only on a
// running job.
func (s *Service) ReflectCloudStatus(ctx context.Context, jobID uint, cloudStatus string) error {
	return s.updateRunning(ctx, jobID, map[string]any{"cloud_status": cloudStatus})
}

// MarkSucceeded records a job whose Cloud build reached a successful terminal
// state, stamping the final Cloud status and artifact digest. Valid only on a
// running job (see finish).
func (s *Service) MarkSucceeded(ctx context.Context, jobID uint, cloudStatus, artifactDigest string) error {
	return s.finish(ctx, jobID, StatusSucceeded, map[string]any{
		"status":          StatusSucceeded,
		"cloud_status":    cloudStatus,
		"artifact_digest": artifactDigest,
	})
}

// MarkFailed records a failed job with a sanitized reason (and the Cloud status
// if the failure was a Cloud build outcome). Valid only on a running job. The
// caller sanitizes — a raw toolchain/transport error can leak paths or tokens.
func (s *Service) MarkFailed(ctx context.Context, jobID uint, cloudStatus, sanitized string) error {
	return s.finish(ctx, jobID, StatusFailed, map[string]any{
		"status":       StatusFailed,
		"cloud_status": cloudStatus,
		"error":        sanitized,
	})
}

// updateRunning applies a non-terminal field update that matches only a running
// job, so a stray update to a queued or already-terminal job is a no-op error
// rather than a silent clobber.
func (s *Service) updateRunning(ctx context.Context, jobID uint, fields map[string]any) error {
	res := s.db.WithContext(ctx).Model(&BuildJob{}).
		Where("id = ? AND status = ?", jobID, StatusRunning).
		Updates(fields)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("cloudbuild: cannot update job %d: not running (missing or already terminal)", jobID)
	}
	return nil
}

// finish applies a terminal update, enforcing the running → terminal transition:
// the update matches only a row still running, so a never-claimed job, an
// already-terminal job re-marked, or a missing row all fall through as
// RowsAffected == 0 and error rather than clobbering a recorded outcome — what
// keeps a late or duplicate worker from overwriting a job's result.
func (s *Service) finish(ctx context.Context, jobID uint, status Status, fields map[string]any) error {
	fields["lease_expires_at"] = nil
	res := s.db.WithContext(ctx).Model(&BuildJob{}).
		Where("id = ? AND status = ?", jobID, StatusRunning).
		Updates(fields)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("cloudbuild: cannot mark job %d as %s: not running (missing or already terminal)", jobID, status)
	}
	return nil
}

// Renew extends a running job's lease (internal/joblease.Keep calls it while
// the worker works the job). It fails once the job is no longer running, e.g.
// because its lease lapsed and ExpireAbandoned failed it.
func (s *Service) Renew(ctx context.Context, jobID uint) error {
	res := s.db.WithContext(ctx).Model(&BuildJob{}).
		Where("id = ? AND status = ?", jobID, StatusRunning).
		Update("lease_expires_at", s.leaseEnd())
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("cloudbuild: cannot renew job %d: not running", jobID)
	}
	return nil
}

// ExpireAbandoned fails every running job whose lease lapsed before Cloud had its
// source: its worker died or was stopped mid-job, so nothing will finish it. It
// reports how many it failed. A running job with no lease was claimed before
// leases existed, by a worker that is gone, and is failed too. The job is not
// re-run (see internal/joblease). One whose build is on Cloud is left for Claim.
func (s *Service) ExpireAbandoned(ctx context.Context) (int64, error) {
	res := s.db.WithContext(ctx).Model(&BuildJob{}).
		Where("status = ? AND (lease_expires_at IS NULL OR lease_expires_at < ?) AND NOT "+inCloud, StatusRunning, s.now().UTC()).
		Updates(map[string]any{"status": StatusFailed, "error": AbandonedReason, "lease_expires_at": nil})
	return res.RowsAffected, res.Error
}

// AbandonedReason is the stored failure of a job ExpireAbandoned failed.
const AbandonedReason = "the worker stopped before the build finished; deploy again"
