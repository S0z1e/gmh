package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"minimalharness/internal/session"
)

// usageRepair quarantines one named usage artifact, reconciles pending markers,
// accepts a lower-bound baseline, or lists recovery status without modifying
// disk (--list). Quarantining previously handled backups and pending markers is
// idempotent; quarantining a healthy usage journal is refused unless
// --allow-healthy is set.
func usageRepair(args []string, stdout, stderr io.Writer) error {
	return usageRepairWithMode(args, false, stdout, stderr)
}

// usageStatus forces read-only listing mode regardless of parsed flags.
func usageStatus(args []string, stdout, stderr io.Writer) error {
	return usageRepairWithMode(args, true, stdout, stderr)
}

func usageRepairWithMode(args []string, forceList bool, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("usage-repair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sessionID := fs.String("session", "", "session id whose usage journal is repaired")
	root := fs.String("root", ".", "workspace root bound to the session")
	list := fs.Bool("list", forceList, "print the usage reconciliation report and blocking artifacts without modifying anything")
	reconcile := fs.Bool("reconcile", false, "reconcile committed and not-dispatched pending markers without quarantining")
	artifact := fs.String("quarantine", "", "artifact path named by the strict metering error")
	allowHealthy := fs.Bool("allow-healthy", false, "allow quarantining a usage journal that loads cleanly (audited)")
	acceptLowerBound := fs.Bool("accept-lower-bound", false, "acknowledge an incomplete or quarantined lower-bound baseline so strict metering enforces caps against recorded totals (audited)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if forceList {
		listDisabled := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "list" && !*list {
				listDisabled = true
			}
		})
		if listDisabled {
			return fmt.Errorf("usage-status is read-only and cannot disable --list")
		}
		*list = true
	}
	if *sessionID == "" {
		return fmt.Errorf("usage-repair requires --session and one of --list, --reconcile, --quarantine, or --accept-lower-bound")
	}
	if *list {
		if *reconcile || *artifact != "" || *allowHealthy || *acceptLowerBound {
			return fmt.Errorf("--list is read-only and cannot be combined with --reconcile, --quarantine, --allow-healthy, or --accept-lower-bound")
		}
		recovery, totals, err := session.InspectUsageRecovery(*sessionID, *root)
		if err != nil {
			return err
		}
		printUsageListReport(stdout, *sessionID, *root, recovery, totals)
		return nil
	}
	if *reconcile {
		if *artifact != "" || *allowHealthy || *acceptLowerBound {
			return fmt.Errorf("--reconcile cannot be combined with --quarantine, --allow-healthy, or --accept-lower-bound")
		}
		store, err := session.Open(*sessionID, session.OpenOptions{Workspace: *root, Existing: true, RepairDamagedUsage: true})
		if err != nil {
			return err
		}
		defer store.Close()
		recovery, err := store.ReconcileUsage()
		if err != nil {
			return err
		}
		if len(recovery.Cleared) > 0 {
			fmt.Fprintf(stdout, "reconciled %d marker(s): %s\n", len(recovery.Cleared), strings.Join(recovery.Cleared, ", "))
		}
		return printPostRepairStatus(stdout, store, *sessionID, *root, recovery)
	}
	if *artifact == "" && !*acceptLowerBound {
		return fmt.Errorf("usage-repair requires --session and one of --list, --reconcile, --quarantine, or --accept-lower-bound")
	}
	store, err := session.Open(*sessionID, session.OpenOptions{Workspace: *root, Existing: true, RepairDamagedUsage: true})
	if err != nil {
		return err
	}
	defer store.Close()
	if *artifact != "" {
		report, err := store.RepairUsageWithOptions(session.UsageRepairQuarantine, *artifact, session.UsageRepairOptions{
			ForceHealthy: *allowHealthy,
		})
		if err != nil {
			return err
		}
		if len(report.Quarantined) > 0 && !report.RecoveredPriorPlan {
			if report.HealthyOverride {
				fmt.Fprintf(stdout, "quarantined %s (healthy override audited)\n", *artifact)
			} else {
				fmt.Fprintf(stdout, "quarantined %s\n", *artifact)
			}
			if report.CarryForward != nil && filepath.Base(report.Quarantined[0]) == "usage.jsonl" {
				fmt.Fprintf(stdout, "carried forward %d attempt(s), %d tokens ($%.4f) to %s\n", report.CarryForward.Attempts, report.CarryForward.Usage.TotalTokens, report.CarryForward.EstimateUSD, report.CarryForward.QuarantinedFile)
			}
		} else if report.RecoveredPriorPlan {
			fmt.Fprintf(stdout, "already absent: %s (finished prior interrupted quarantine)\n", *artifact)
		} else {
			fmt.Fprintf(stdout, "already absent: %s\n", *artifact)
		}
	}
	if *acceptLowerBound {
		_, changed, err := store.AcceptUsageLowerBound()
		if err != nil {
			return err
		}
		if changed {
			fmt.Fprintf(stdout, "accepted lower-bound baseline for session %s\n", *sessionID)
		} else {
			fmt.Fprintf(stdout, "lower-bound baseline already accepted or complete for session %s\n", *sessionID)
		}
	}
	recovery, err := store.UsageRecovery()
	if err != nil {
		return err
	}
	return printPostRepairStatus(stdout, store, *sessionID, *root, recovery)
}

func printUsageReadiness(stdout io.Writer, sessionID, root string, totals session.UsageTotals, readyMsg, completeMsg string) {
	if !totals.TokenCountsComplete() && !totals.LowerBoundTokensAccepted() {
		fmt.Fprintf(stdout, "strict metering still blocked: %s\n", session.IncompleteUsageError(sessionID, root, totals))
		return
	}
	if totals.UnpricedAttempts() > 0 && !totals.LowerBoundCostAccepted() {
		fmt.Fprintf(stdout, "strict metering still blocked for cost caps: %s\n", session.IncompleteUsageError(sessionID, root, totals))
		return
	}
	if !totals.TokenCountsComplete() || totals.UnpricedAttempts() > 0 {
		fmt.Fprintln(stdout, readyMsg)
		return
	}
	fmt.Fprintln(stdout, completeMsg)
}

func printPostRepairStatus(stdout io.Writer, store *session.Store, sessionID, root string, recovery session.UsageReconciliation) error {
	if len(recovery.Artifacts) > 0 {
		fmt.Fprintln(stdout, "still blocking strict metering:")
		for _, item := range recovery.Artifacts {
			fmt.Fprintf(stdout, "%s\t%s\t%s\n", item.Path, item.Kind, strings.ReplaceAll(item.Reason, "\n", " "))
		}
		return nil
	}
	totals, err := store.UsageTotals()
	if err != nil {
		return err
	}
	printUsageReadiness(stdout, sessionID, root, totals,
		"persisted lower-bound usage baseline ready (strict session caps enforce against recorded totals when required rates are configured)",
		"recovery gap cleared")
	return nil
}

func printUsageListReport(stdout io.Writer, sessionID, root string, recovery session.UsageReconciliation, totals session.UsageTotals) {
	fmt.Fprintf(stdout, "session %s: recovery_gap=%t attempts=%d tokens=%d est_usd=$%.4f chain_sequences=%d legacy_history=%t lower_bound=%t lower_bound_accepted=%t\n",
		sessionID, recovery.RecoveryGap, totals.Attempts, totals.Usage.TotalTokens, totals.EstimateUSD, recovery.ChainSequences, totals.LegacyHistory, totals.LowerBound, recovery.LowerBoundAccepted)
	if recovery.CarryForward != nil {
		fmt.Fprintf(stdout, "carry_forward: %d attempt(s), %d tokens ($%.4f) from %s\n",
			recovery.CarryForward.Attempts, recovery.CarryForward.Usage.TotalTokens, recovery.CarryForward.EstimateUSD, recovery.CarryForward.QuarantinedFile)
	}
	if len(recovery.States) > 0 {
		ids := make([]string, 0, len(recovery.States))
		for id := range recovery.States {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		fmt.Fprintln(stdout, "marker states:")
		for _, id := range ids {
			fmt.Fprintf(stdout, "%s\t%s\n", id, recovery.States[id])
		}
	}
	if len(recovery.Artifacts) > 0 {
		fmt.Fprintln(stdout, "blocking artifacts:")
		var hasTornTail, hasPendingPlan, hasRollbackPlan, hasInvalidPlan, hasMissingJournal, hasQuarantinable bool
		for _, item := range recovery.Artifacts {
			fmt.Fprintf(stdout, "%s\t%s\t%s\n", item.Path, item.Kind, strings.ReplaceAll(item.Reason, "\n", " "))
			switch item.Kind {
			case "torn_tail":
				hasTornTail = true
			case "pending_quarantine_plan":
				hasPendingPlan = true
			case "pending_quarantine_rollback":
				hasRollbackPlan = true
			case "invalid_quarantine_plan":
				hasInvalidPlan = true
			case "missing_journal":
				hasMissingJournal = true
			default:
				hasQuarantinable = true
			}
		}
		if hasInvalidPlan {
			fmt.Fprintln(stdout, "repair blocked: invalid quarantine plan cannot be resumed automatically; inspect or remove the corrupt plan file before opening or reconciling")
		}
		if hasRollbackPlan {
			fmt.Fprintf(stdout, "repair: harness usage-repair --root %s --session %s --reconcile (rolls back the staged plan and leaves the artifact in place to quarantine)\n", root, sessionID)
		}
		if hasTornTail {
			fmt.Fprintf(stdout, "repair: harness usage-repair --root %s --session %s --reconcile (extracts torn tail into a recovery_backup artifact for --quarantine)\n", root, sessionID)
		}
		if hasMissingJournal {
			fmt.Fprintf(stdout, "repair: harness usage-repair --root %s --session %s --reconcile (records a discontinuity marker for the missing journal)\n", root, sessionID)
		}
		if hasPendingPlan {
			fmt.Fprintf(stdout, "repair: harness usage-repair --root %s --session %s --reconcile (resumes and finalizes the interrupted quarantine)\n", root, sessionID)
		}
		if hasQuarantinable {
			fmt.Fprintf(stdout, "repair: harness usage-repair --root %s --session %s --quarantine <artifact>\n", root, sessionID)
		}
		return
	}
	fmt.Fprintln(stdout, "blocking artifacts: none")
	printUsageReadiness(stdout, sessionID, root, totals,
		"status: persisted lower-bound usage baseline ready",
		"status: healthy")
}

func runUsageRepair(args []string) {
	if err := usageRepair(args, os.Stdout, os.Stderr); err != nil {
		fatal(err)
	}
}

func runUsageStatus(args []string) {
	if err := usageStatus(args, os.Stdout, os.Stderr); err != nil {
		fatal(err)
	}
}
