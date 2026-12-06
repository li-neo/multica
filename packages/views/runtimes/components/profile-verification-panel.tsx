"use client";

import { useEffect, useRef, useState } from "react";
import {
  AlertTriangle,
  ChevronDown,
  CircleCheck,
  Info,
  Loader2,
} from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import { cn } from "@multica/ui/lib/utils";
import { useT } from "../../i18n";
import { daemonRuntimesDocsHref } from "./runtime-docs";
import {
  errorAllowsRetry,
  normalizeStage,
  truncateVerificationDetail,
  type VerificationPanelState,
} from "./profile-verification";

// Presentational only: the state machine that owns requests lives in
// runtime-profiles-dialog.tsx. Shared by web and desktop.

export function ProfileVerificationPanel({
  state,
  mode,
  command,
  onRetry,
  onContinueAnyway,
}: {
  state: VerificationPanelState;
  mode: "create" | "edit";
  command: string;
  onRetry: () => void;
  onContinueAnyway: () => void;
}) {
  const { t, i18n } = useT("runtimes");
  const titleRef = useRef<HTMLDivElement>(null);
  const [detailsOpen, setDetailsOpen] = useState(false);

  // Move focus to the status so a keyboard/screen-reader user lands on the
  // outcome the submit produced. Passed states do not steal focus; the toast
  // announces them.
  useEffect(() => {
    if (
      state.kind === "verifying" ||
      state.kind === "failed" ||
      state.kind === "unsupported"
    ) {
      titleRef.current?.focus();
    }
  }, [state.kind]);

  useEffect(() => {
    setDetailsOpen(false);
  }, [state.kind]);

  const machine = state.machine ?? t(($) => $.profiles.verification.machine_unknown);

  if (state.kind === "verifying") {
    return (
      <div
        role="status"
        aria-live="polite"
        className="rounded-md border bg-background px-3 py-2.5"
      >
        <div className="flex items-start gap-2">
          <Loader2
            aria-hidden="true"
            className="mt-0.5 size-4 shrink-0 animate-spin text-info"
          />
          <div ref={titleRef} tabIndex={-1} className="min-w-0 space-y-0.5 outline-none">
            <p className="text-body font-medium text-foreground">
              {t(($) => $.profiles.verification.verifying_title, { command })}
            </p>
            <p className="text-caption text-muted-foreground">
              {state.slow
                ? t(($) => $.profiles.verification.verifying_slow_hint, { machine })
                : t(($) => $.profiles.verification.verifying_hint, { machine })}
            </p>
          </div>
        </div>
      </div>
    );
  }

  if (state.kind === "passed") {
    return (
      <div
        role="status"
        aria-live="polite"
        className="rounded-md border border-success/30 bg-success/5 px-3 py-2.5"
      >
        <div className="flex items-start gap-2">
          <CircleCheck
            aria-hidden="true"
            className="mt-0.5 size-4 shrink-0 text-success"
          />
          <div className="min-w-0 space-y-0.5">
            <p className="text-body font-medium text-foreground">
              {t(($) => $.profiles.verification.passed_title)}
            </p>
            <p className="text-caption text-muted-foreground">
              {t(($) => $.profiles.verification.passed_hint, { machine })}
            </p>
          </div>
        </div>
      </div>
    );
  }

  if (state.kind === "unsupported") {
    return (
      <div
        role="alert"
        className="rounded-md border border-warning/40 bg-warning/5 px-3 py-2.5"
      >
        <div className="flex items-start gap-2">
          <Info aria-hidden="true" className="mt-0.5 size-4 shrink-0 text-warning" />
          <div className="min-w-0 flex-1 space-y-1">
            <div ref={titleRef} tabIndex={-1} className="outline-none">
              <p className="text-body font-medium text-foreground">
                {t(($) => $.profiles.verification.legacy_title)}
              </p>
            </div>
            <p className="text-caption leading-[18px] text-foreground">
              {t(($) => $.profiles.verification.legacy_body, { machine })}
            </p>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <a
                href={daemonRuntimesDocsHref(i18n.language)}
                target="_blank"
                rel="noopener noreferrer"
                className="inline-flex items-center gap-1 rounded-sm text-caption font-medium text-foreground underline underline-offset-2 transition-colors hover:text-foreground/80 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
              >
                {t(($) => $.profiles.verification.legacy_upgrade)}
              </a>
              <Button type="button" size="sm" onClick={onContinueAnyway}>
                {mode === "create"
                  ? t(($) => $.profiles.verification.legacy_create_anyway)
                  : t(($) => $.profiles.verification.legacy_save_anyway)}
              </Button>
            </div>
          </div>
        </div>
      </div>
    );
  }

  const stage = state.kind === "failed" ? normalizeStage(state.stage) : null;
  const detail =
    state.kind === "failed" ? truncateVerificationDetail(state.detail) : null;
  const canRetry =
    state.kind === "failed" ? true : errorAllowsRetry(state.code);

  const stageTitle = (): string => {
    switch (stage) {
      case "machine_offline":
        return t(($) => $.profiles.verification.stage_machine_offline);
      case "command_not_found":
        return t(($) => $.profiles.verification.stage_command_not_found);
      case "not_executable":
        return t(($) => $.profiles.verification.stage_not_executable);
      case "version_too_low":
        return t(($) => $.profiles.verification.stage_version_too_low);
      case "timeout":
        return t(($) => $.profiles.verification.stage_timeout);
      default:
        return t(($) => $.profiles.verification.stage_unknown);
    }
  };

  const stageReason = (): string => {
    switch (stage) {
      case "machine_offline":
        return mode === "create"
          ? t(($) => $.profiles.verification.reason_machine_offline, { machine })
          : t(($) => $.profiles.verification.reason_machine_offline_edit, { machine });
      case "command_not_found":
        return t(($) => $.profiles.verification.reason_command_not_found, { command, machine });
      case "not_executable":
        return t(($) => $.profiles.verification.reason_not_executable, { command, machine });
      case "version_too_low":
        return t(($) => $.profiles.verification.reason_version_too_low, { command, machine });
      case "timeout":
        return t(($) => $.profiles.verification.reason_timeout, { machine });
      default:
        return t(($) => $.profiles.verification.reason_unknown, { command, machine });
    }
  };

  const errorReason = (code: string): string => {
    switch (code) {
      case "network":
        return t(($) => $.profiles.verification.error_network);
      case "permission":
        return t(($) => $.profiles.verification.error_permission);
      case "machine_missing":
        return t(($) => $.profiles.verification.error_machine_missing);
      case "expired":
        return t(($) => $.profiles.verification.error_expired);
      default:
        return t(($) => $.profiles.verification.error_generic);
    }
  };

  return (
    <div
      role="alert"
      className="rounded-md border border-destructive/30 bg-destructive/5 px-3 py-2.5"
    >
      <div className="flex items-start gap-2">
        <AlertTriangle
          aria-hidden="true"
          className="mt-0.5 size-4 shrink-0 text-destructive"
        />
        <div className="min-w-0 flex-1 space-y-1">
          <div ref={titleRef} tabIndex={-1} className="outline-none">
            <p className="text-body font-medium text-destructive">
              {state.kind === "failed"
                ? stageTitle()
                : t(($) => $.profiles.verification.failed_title)}
            </p>
          </div>
          <p className="text-caption text-muted-foreground">
            {t(($) => $.profiles.verification.machine_label)} · {machine}
          </p>
          <p className="text-caption leading-[18px] text-foreground">
            {state.kind === "failed" ? stageReason() : errorReason(state.code)}
          </p>

          {state.kind === "failed" && (detail || state.version || state.stage) && (
            <div>
              <button
                type="button"
                aria-expanded={detailsOpen}
                onClick={() => setDetailsOpen((open) => !open)}
                className="inline-flex items-center gap-1 rounded-sm text-micro font-medium text-muted-foreground transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
              >
                <ChevronDown
                  aria-hidden="true"
                  className={cn("size-3 transition-transform", detailsOpen && "rotate-180")}
                />
                {t(($) => $.profiles.verification.details_toggle)}
              </button>
              {detailsOpen && (
                <div className="mt-1 space-y-1 text-micro">
                  <div className="flex gap-1">
                    <span className="text-muted-foreground">
                      {t(($) => $.profiles.verification.details_stage)}:
                    </span>
                    <span className="font-mono text-foreground">{state.stage}</span>
                  </div>
                  {state.version && (
                    <div className="flex gap-1">
                      <span className="text-muted-foreground">
                        {t(($) => $.profiles.verification.details_version)}:
                      </span>
                      <span className="font-mono text-foreground">{state.version}</span>
                    </div>
                  )}
                  {detail && (
                    <div className="space-y-0.5">
                      <span className="text-muted-foreground">
                        {t(($) => $.profiles.verification.details_output)}:
                      </span>
                      <pre className="max-h-24 overflow-y-auto whitespace-pre-wrap break-words rounded-sm bg-background px-2 py-1 font-mono">
                        {detail}
                      </pre>
                    </div>
                  )}
                </div>
              )}
            </div>
          )}

          {canRetry && (
            <div className="flex justify-end">
              <Button type="button" size="sm" onClick={onRetry}>
                {t(($) => $.profiles.verification.retry)}
              </Button>
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
