package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/woodleighschool/metabasis/internal/reconcile"
)

type reconciler interface {
	ReconcileAll(context.Context) ([]reconcile.Result, error)
	ReconcileDue(context.Context) ([]reconcile.Result, error)
	NextWake(context.Context) (*time.Time, error)
}

func runLoop(ctx context.Context, interval time.Duration, service reconciler, wake <-chan struct{}, logger *slog.Logger) {
	runCycle(ctx, service.ReconcileAll, logger)
	for ctx.Err() == nil {
		delay := interval
		if next, err := service.NextWake(ctx); ctx.Err() != nil {
			return
		} else if err != nil {
			logger.ErrorContext(ctx, "calculate next reconciliation wake", "error", err)
		} else if next != nil {
			until := max(time.Until(*next), 0)
			delay = min(delay, until)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(delay):
		}
		runCycle(ctx, service.ReconcileDue, logger)
	}
}

func runCycle(
	ctx context.Context,
	reconcileSubjects func(context.Context) ([]reconcile.Result, error),
	logger *slog.Logger,
) {
	started := time.Now()
	results, err := reconcileSubjects(ctx)
	for _, result := range results {
		if ctx.Err() != nil && len(result.AddedGroups)+len(result.RemovedGroups) == 0 {
			continue
		}
		rule := ""
		if result.Plan != nil {
			rule = result.Plan.Rule
		}
		attributes := []any{
			"subject", result.Subject,
			"rule", rule,
			"added_groups", result.AddedGroups,
			"removed_groups", result.RemovedGroups,
		}
		switch {
		case ctx.Err() != nil:
			logger.InfoContext(ctx, "memberships changed before shutdown", attributes...)
		case result.Error != "":
			logger.WarnContext(ctx, "subject reconciliation failed", append(attributes, "error", result.Error)...)
		case result.Plan != nil && result.Plan.SkipReason != "":
			level := slog.LevelInfo
			if !result.Plan.User.Present && result.Plan.NextTransition != nil {
				level = slog.LevelWarn
			}
			logger.Log(ctx, level, "subject skipped", "subject", result.Subject, "reason", result.Plan.SkipReason)
		case len(result.AddedGroups) != 0 || len(result.RemovedGroups) != 0:
			logger.InfoContext(ctx, "subject reconciled", attributes...)
		default:
			logger.DebugContext(ctx, "subject reconciled", attributes...)
		}
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		logger.ErrorContext(ctx, "reconciliation cycle failed", "subjects", len(results), "duration", time.Since(started), "error", err)
		return
	}
	logger.DebugContext(ctx, "reconciliation cycle complete", "subjects", len(results), "duration", time.Since(started))
}
