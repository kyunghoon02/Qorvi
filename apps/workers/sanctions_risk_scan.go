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
)

const workerModeSanctionsRiskScan = "sanctions-risk-scan"

const (
	// One run assesses at most this many addresses. An assessment is up to
	// about twenty queries, so the limit bounds how long a run holds the
	// database; the rest wait for the next run.
	defaultSanctionsRiskScanLimit = 200
	// Enough failures to see what went wrong without filling the job record.
	sanctionsRiskScanMaxRecordedErrors = 5
)

// SanctionsRiskScanService assesses the sanctions risk of watchlisted
// addresses and sends an alert when an assessment is news.
//
// It runs once per invocation; a scheduler decides how often. Each run takes
// the addresses assessed longest ago, traces them, applies the rule table,
// stores the result and, where the level is above none, offers it to the
// alert rules of the watchlists the address is on.
//
// A run can stop anywhere and be run again. An alert is deduplicated on the
// assessment's revision, which only moves when the level goes up or a new
// sanctioned address appears, so repeating a run does not repeat its alerts.
type SanctionsRiskScanService struct {
	Targets   db.SanctionsRiskStore
	Graph     db.ExposureGraphReader
	Sanctions db.SanctionsScreeningReader
	Alerts    AlertSignalDispatcher
	JobRuns   db.JobRunStore
	Now       func() time.Time
	// Limit is the most addresses one run assesses. Zero means the default.
	Limit int
	// Limits bounds each trace. The zero value means the trace defaults.
	Limits domain.ExposureLimits
}

type SanctionsRiskScanReport struct {
	ListPublishedOn time.Time
	// Selected is how many addresses the run took on, Assessed how many it
	// finished, Failed how many it gave up on.
	Selected int
	Assessed int
	Failed   int
	// ByLevel counts the assessed addresses by level.
	ByLevel map[domain.SanctionsRiskLevel]int
	// Incomplete counts assessments whose trace a limit cut short.
	Incomplete int
	// Changed counts assessments that were news.
	Changed int
	// AlertEvents counts alert events created, AlertsDeduped rules that had
	// already been told about the same revision, AlertsSuppressed rules that
	// declined (severity threshold, snooze, cooldown).
	AlertEvents      int
	AlertsDeduped    int
	AlertsSuppressed int
	AlertFailures    int
	Errors           []string
}

func (s SanctionsRiskScanService) RunScan(ctx context.Context) (SanctionsRiskScanReport, error) {
	report := SanctionsRiskScanReport{ByLevel: map[domain.SanctionsRiskLevel]int{}}
	if s.Targets == nil {
		return report, fmt.Errorf("sanctions risk store is required")
	}
	if s.Graph == nil {
		return report, fmt.Errorf("transfer reader is required")
	}
	if s.Sanctions == nil {
		return report, fmt.Errorf("sanctions list reader is required")
	}

	startedAt := s.now().UTC()

	// Without a stored list every address would come out as "none", and that
	// would be saved as if someone had checked.
	state, err := s.Sanctions.ReadSanctionsListState(ctx, domain.SanctionsListOFACSDN)
	if err != nil {
		s.recordJobRun(ctx, startedAt, db.JobRunStatusFailed, report, map[string]any{"stage": "list_state", "error": err.Error()})
		return report, fmt.Errorf("read sanctions list state: %w", err)
	}
	report.ListPublishedOn = state.PublishedOn

	targets, err := s.Targets.ListSanctionsRiskScanTargets(ctx, s.limit())
	if err != nil {
		s.recordJobRun(ctx, startedAt, db.JobRunStatusFailed, report, map[string]any{"stage": "targets", "error": err.Error()})
		return report, err
	}
	report.Selected = len(targets)

	source := db.ExposureTraceSource{Graph: s.Graph, Sanctions: s.Sanctions, Chain: domain.ChainEVM}
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			s.recordJobRun(ctx, startedAt, db.JobRunStatusFailed, report, map[string]any{"stage": "scan", "error": err.Error()})
			return report, err
		}
		if err := s.scanTarget(ctx, source, state, target, &report); err != nil {
			// One address that cannot be assessed must not stop the others.
			// Its stored row is left as it was, so the next run takes it first.
			report.Failed++
			if len(report.Errors) < sanctionsRiskScanMaxRecordedErrors {
				report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", target.Address, err))
			}
		}
	}

	if report.Selected > 0 && report.Assessed == 0 {
		err := fmt.Errorf("sanctions risk scan assessed none of %d addresses", report.Selected)
		s.recordJobRun(ctx, startedAt, db.JobRunStatusFailed, report, map[string]any{"stage": "scan", "error": err.Error()})
		return report, err
	}
	s.recordJobRun(ctx, startedAt, db.JobRunStatusSucceeded, report, nil)
	return report, nil
}

// scanTarget assesses one address: trace, rules, compare, store, alert.
func (s SanctionsRiskScanService) scanTarget(
	ctx context.Context,
	source db.ExposureTraceSource,
	state domain.SanctionsListState,
	target db.SanctionsRiskScanTarget,
	report *SanctionsRiskScanReport,
) error {
	direct, err := source.SanctionedAddresses(ctx, []string{target.Address})
	if err != nil {
		return fmt.Errorf("screen address: %w", err)
	}

	var findings []domain.ExposureFinding
	var coverage []domain.ExposureCoverage
	for _, direction := range []domain.ExposureDirection{domain.ExposureDirectionInbound, domain.ExposureDirectionOutbound} {
		trace, err := domain.RunExposureTrace(ctx, source, target.Address, direction, s.Limits)
		if err != nil {
			return fmt.Errorf("trace %s: %w", direction, err)
		}
		findings = append(findings, trace.Findings()...)
		coverage = append(coverage, trace.Coverage())
	}

	assessment := domain.AssessSanctionsRisk(target.Address, direct[target.Address], findings, coverage)
	change := domain.CompareSanctionsRisk(target.Previous, assessment)
	assessedAt := s.now().UTC()

	// Stored before alerting. If the alert step fails, the next run finds the
	// same revision and offers it again; the rules that already have an event
	// for it are skipped by the dedup key.
	if err := s.Targets.SaveSanctionsRiskAssessment(ctx, db.SanctionsRiskRecord{
		Chain:           domain.ChainEVM,
		Address:         target.Address,
		Assessment:      assessment,
		Revision:        change.Revision,
		ListPublishedOn: state.PublishedOn,
		AssessedAt:      assessedAt,
	}); err != nil {
		return err
	}

	report.Assessed++
	report.ByLevel[assessment.Level]++
	if assessment.Incomplete {
		report.Incomplete++
	}
	if change.Newsworthy() {
		report.Changed++
	}

	severity, alertable := assessment.Level.AlertSeverity()
	if !alertable || s.Alerts == nil {
		return nil
	}
	payload := map[string]any{
		"risk_level":        string(assessment.Level),
		"revision":          change.Revision,
		"level_raised":      change.Raised,
		"new_reason_keys":   change.NewReasonKeys,
		"incomplete":        assessment.Incomplete,
		"reasons":           assessment.Summary(),
		"list_source":       state.ListSource,
		"list_published_on": state.PublishedOn.UTC().Format(time.DateOnly),
		"assessed_at":       assessedAt.Format(time.RFC3339),
	}
	// A watchlist stores the address as its owner typed it, and alert rules
	// are matched on that spelling, so every spelling gets the signal.
	for _, itemKey := range target.ItemKeys {
		_, spelled, _ := strings.Cut(itemKey, ":")
		dispatched, err := s.Alerts.DispatchWalletSignal(ctx, WalletSignalAlertRequest{
			WalletRef:  db.WalletRef{Chain: domain.ChainEVM, Address: spelled},
			SignalType: alertSignalTypeSanctionsRisk,
			Severity:   severity,
			ObservedAt: assessedAt.Format(time.RFC3339),
			Payload:    payload,
			DedupToken: fmt.Sprintf("revision-%d", change.Revision),
		})
		report.AlertEvents += dispatched.EventsCreated
		report.AlertsDeduped += dispatched.DedupedRules
		report.AlertsSuppressed += dispatched.SuppressedRules
		if err != nil {
			// The assessment is stored; only the announcement is missing, and
			// the next run makes it.
			report.AlertFailures++
			if len(report.Errors) < sanctionsRiskScanMaxRecordedErrors {
				report.Errors = append(report.Errors, fmt.Sprintf("%s: alert: %v", target.Address, err))
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
		}
	}
	return nil
}

func (s SanctionsRiskScanService) limit() int {
	if s.Limit <= 0 {
		return defaultSanctionsRiskScanLimit
	}
	return s.Limit
}

func (s SanctionsRiskScanService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s SanctionsRiskScanService) recordJobRun(
	ctx context.Context,
	startedAt time.Time,
	status db.JobRunStatus,
	report SanctionsRiskScanReport,
	extra map[string]any,
) {
	if s.JobRuns == nil {
		return
	}
	details := map[string]any{
		"selected":          report.Selected,
		"assessed":          report.Assessed,
		"failed":            report.Failed,
		"incomplete":        report.Incomplete,
		"changed":           report.Changed,
		"alert_events":      report.AlertEvents,
		"alerts_deduped":    report.AlertsDeduped,
		"alerts_suppressed": report.AlertsSuppressed,
		"alert_failures":    report.AlertFailures,
		"by_level":          sanctionsRiskLevelCounts(report.ByLevel),
	}
	if !report.ListPublishedOn.IsZero() {
		details["list_published_on"] = report.ListPublishedOn.UTC().Format(time.DateOnly)
	}
	if len(report.Errors) > 0 {
		details["errors"] = report.Errors
	}
	for key, value := range extra {
		details[key] = value
	}
	finishedAt := s.now().UTC()
	// A failed run is usually recorded after its context was cancelled; the
	// record still has to be written.
	_ = s.JobRuns.RecordJobRun(context.WithoutCancel(ctx), db.JobRunEntry{
		JobName:    workerModeSanctionsRiskScan,
		Status:     status,
		StartedAt:  startedAt,
		FinishedAt: &finishedAt,
		Details:    details,
	})
}

func sanctionsRiskLevelCounts(byLevel map[domain.SanctionsRiskLevel]int) map[string]int {
	counts := make(map[string]int, len(byLevel))
	for level, count := range byLevel {
		counts[string(level)] = count
	}
	return counts
}

func runSanctionsRiskScanMode(ctx context.Context, service SanctionsRiskScanService) (string, error) {
	report, err := service.RunScan(ctx)
	if err != nil {
		return "", err
	}
	return buildSanctionsRiskScanSummary(report), nil
}

func buildSanctionsRiskScanSummary(report SanctionsRiskScanReport) string {
	return fmt.Sprintf(
		"Sanctions risk scan complete (list=%s, selected=%d, assessed=%d, failed=%d, critical=%d, high=%d, medium=%d, low=%d, none=%d, incomplete=%d, changed=%d, alert_events=%d, alerts_deduped=%d, alerts_suppressed=%d, alert_failures=%d)",
		report.ListPublishedOn.UTC().Format(time.DateOnly),
		report.Selected,
		report.Assessed,
		report.Failed,
		report.ByLevel[domain.SanctionsRiskCritical],
		report.ByLevel[domain.SanctionsRiskHigh],
		report.ByLevel[domain.SanctionsRiskMedium],
		report.ByLevel[domain.SanctionsRiskLow],
		report.ByLevel[domain.SanctionsRiskNone],
		report.Incomplete,
		report.Changed,
		report.AlertEvents,
		report.AlertsDeduped,
		report.AlertsSuppressed,
		report.AlertFailures,
	)
}

func sanctionsRiskScanLimitFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("QORVI_SANCTIONS_RISK_SCAN_LIMIT"))
	if raw == "" {
		return defaultSanctionsRiskScanLimit
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return defaultSanctionsRiskScanLimit
	}
	return parsed
}
