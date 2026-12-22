package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
	"github.com/qorvi/qorvi/packages/providers"
)

const workerModeSanctionsListSync = "sanctions-list-sync"

const (
	// OFAC has removed several addresses in one action (Tornado Cash, March
	// 2025), so removals are normal. Losing most of the list in one run is not:
	// it points at a truncated or restructured download, not at a delisting.
	defaultSanctionsSyncMaxRemovalRatio = 0.5
	// Below this many stored addresses the ratio is too coarse to mean anything.
	sanctionsSyncRemovalGuardMinimum = 20
)

// ErrSanctionsSyncTooManyRemovals stops a sync that would remove more of the
// stored list than MaxRemovalRatio allows. The stored list is left as it was.
var ErrSanctionsSyncTooManyRemovals = errors.New("sanctions list sync would remove too many addresses")

type SanctionsListSource interface {
	FetchSanctionsList(context.Context) (providers.SanctionsListPublication, error)
}

// SanctionsListSyncService keeps the stored sanctions list equal to the latest
// publication. It runs once per invocation; a scheduler decides how often.
type SanctionsListSyncService struct {
	Source  SanctionsListSource
	Store   db.SanctionsListStore
	JobRuns db.JobRunStore
	Now     func() time.Time
	// MaxRemovalRatio is the largest share of stored addresses one run may
	// remove. Zero means the default; 1 or more turns the guard off.
	MaxRemovalRatio float64
}

type SanctionsListSyncReport struct {
	ListSource         string
	PublishedOn        time.Time
	PartiesScanned     int
	AddressesPublished int
	Added              int
	Reinstated         int
	Updated            int
	Removed            int
	Unchanged          int
}

func (s SanctionsListSyncService) RunSync(ctx context.Context) (SanctionsListSyncReport, error) {
	if s.Source == nil {
		return SanctionsListSyncReport{}, fmt.Errorf("sanctions list source is required")
	}
	if s.Store == nil {
		return SanctionsListSyncReport{}, fmt.Errorf("sanctions list store is required")
	}

	startedAt := s.now().UTC()

	publication, err := s.Source.FetchSanctionsList(ctx)
	if err != nil {
		s.recordJobRun(ctx, startedAt, db.JobRunStatusFailed, map[string]any{
			"stage": "fetch",
			"error": err.Error(),
		})
		return SanctionsListSyncReport{}, err
	}

	report := SanctionsListSyncReport{
		ListSource:         publication.ListSource,
		PublishedOn:        publication.PublishedOn,
		PartiesScanned:     publication.PartiesScanned,
		AddressesPublished: len(publication.Addresses),
	}

	// The list has carried digital currency addresses since 2018. A publication
	// without any is a broken download, and applying it would mark every stored
	// address as removed.
	if len(publication.Addresses) == 0 {
		err := fmt.Errorf("sanctions list %s was published without any digital currency address", publication.ListSource)
		s.recordJobRun(ctx, startedAt, db.JobRunStatusFailed, s.details(report, map[string]any{
			"stage": "validate",
			"error": err.Error(),
		}))
		return report, err
	}

	plan, err := s.Store.SyncSanctionsList(ctx, db.SanctionsListSyncRequest{
		ListSource:  publication.ListSource,
		PublishedOn: publication.PublishedOn,
		Addresses:   publication.Addresses,
		SyncedAt:    startedAt,
		Approve:     s.approve,
	})
	report.Added = len(plan.Added)
	report.Reinstated = len(plan.Reinstated)
	report.Updated = len(plan.Updated)
	report.Removed = len(plan.Removed)
	report.Unchanged = plan.Unchanged
	if err != nil {
		s.recordJobRun(ctx, startedAt, db.JobRunStatusFailed, s.details(report, map[string]any{
			"stage": "apply",
			"error": err.Error(),
		}))
		return report, err
	}

	s.recordJobRun(ctx, startedAt, db.JobRunStatusSucceeded, s.details(report, nil))
	return report, nil
}

// approve is the last check before the store writes anything.
func (s SanctionsListSyncService) approve(plan domain.SanctionsListSyncPlan) error {
	limit := s.maxRemovalRatio()
	if limit >= 1 || plan.PreviouslyActive < sanctionsSyncRemovalGuardMinimum {
		return nil
	}
	if ratio := plan.RemovalRatio(); ratio > limit {
		return fmt.Errorf(
			"%w: %d of %d stored addresses (%.0f%%, limit %.0f%%)",
			ErrSanctionsSyncTooManyRemovals,
			len(plan.Removed),
			plan.PreviouslyActive,
			ratio*100,
			limit*100,
		)
	}
	return nil
}

func (s SanctionsListSyncService) maxRemovalRatio() float64 {
	if s.MaxRemovalRatio <= 0 {
		return defaultSanctionsSyncMaxRemovalRatio
	}
	return s.MaxRemovalRatio
}

func (s SanctionsListSyncService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s SanctionsListSyncService) details(report SanctionsListSyncReport, extra map[string]any) map[string]any {
	details := map[string]any{
		"list_source":         report.ListSource,
		"parties_scanned":     report.PartiesScanned,
		"addresses_published": report.AddressesPublished,
		"added":               report.Added,
		"reinstated":          report.Reinstated,
		"updated":             report.Updated,
		"removed":             report.Removed,
		"unchanged":           report.Unchanged,
	}
	if !report.PublishedOn.IsZero() {
		details["published_on"] = report.PublishedOn.Format(time.DateOnly)
	}
	for key, value := range extra {
		details[key] = value
	}
	return details
}

func (s SanctionsListSyncService) recordJobRun(
	ctx context.Context,
	startedAt time.Time,
	status db.JobRunStatus,
	details map[string]any,
) {
	if s.JobRuns == nil {
		return
	}
	finishedAt := s.now().UTC()
	// A failed run is usually recorded after its context was cancelled; the
	// record still has to be written.
	_ = s.JobRuns.RecordJobRun(context.WithoutCancel(ctx), db.JobRunEntry{
		JobName:    workerModeSanctionsListSync,
		Status:     status,
		StartedAt:  startedAt,
		FinishedAt: &finishedAt,
		Details:    details,
	})
}

func runSanctionsListSyncMode(ctx context.Context, service SanctionsListSyncService) (string, error) {
	report, err := service.RunSync(ctx)
	if err != nil {
		return "", err
	}
	return buildSanctionsListSyncSummary(report), nil
}

func buildSanctionsListSyncSummary(report SanctionsListSyncReport) string {
	return fmt.Sprintf(
		"Sanctions list sync complete (list=%s, published=%s, parties=%d, addresses=%d, added=%d, reinstated=%d, updated=%d, removed=%d, unchanged=%d)",
		report.ListSource,
		report.PublishedOn.Format(time.DateOnly),
		report.PartiesScanned,
		report.AddressesPublished,
		report.Added,
		report.Reinstated,
		report.Updated,
		report.Removed,
		report.Unchanged,
	)
}

func sanctionsListURLFromEnv() string {
	return strings.TrimSpace(os.Getenv("QORVI_SANCTIONS_OFAC_SDN_URL"))
}

func sanctionsSyncMaxRemovalRatioFromEnv() float64 {
	raw := strings.TrimSpace(os.Getenv("QORVI_SANCTIONS_SYNC_MAX_REMOVAL_RATIO"))
	if raw == "" {
		return defaultSanctionsSyncMaxRemovalRatio
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || parsed <= 0 {
		return defaultSanctionsSyncMaxRemovalRatio
	}
	return parsed
}
