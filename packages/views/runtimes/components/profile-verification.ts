import type { RuntimeProfileVerificationErrorCode } from "@multica/core/runtimes";

// Pure verification helpers for the shared runtime-profile dialog (NEOL-14).
// Kept request-free so the state machine can be unit tested.

/**
 * The tuple the server gates a write on. Display name and description are
 * deliberately absent (BR-1): editing them never triggers a probe.
 */
export interface ProfileVerificationTuple {
  daemonId: string | null | undefined;
  runtimeType: string;
  commandName: string;
  fixedArgs: readonly string[];
}

export function verificationSignature(tuple: ProfileVerificationTuple): string {
  return JSON.stringify([
    tuple.daemonId ?? "",
    tuple.runtimeType,
    tuple.commandName,
    [...tuple.fixedArgs],
  ]);
}

/** True when the new tuple needs a probe because it differs from the old one. */
export function tupleChanged(
  before: ProfileVerificationTuple,
  after: ProfileVerificationTuple,
): boolean {
  return verificationSignature(before) !== verificationSignature(after);
}

/** Stages with dedicated copy. Anything else falls back to the generic title. */
export type VerificationStage =
  | "machine_offline"
  | "command_not_found"
  | "not_executable"
  | "version_too_low"
  | "timeout"
  | "unknown";

const KNOWN_STAGES = new Set([
  "machine_offline",
  "command_not_found",
  "not_executable",
  "version_too_low",
  "timeout",
]);

export function normalizeStage(
  stage: string | null | undefined,
): VerificationStage {
  if (stage && KNOWN_STAGES.has(stage)) {
    return stage as VerificationStage;
  }
  return "unknown";
}

/** Request-layer error codes that get their own copy. */
export type VerificationRequestErrorCode = Exclude<
  RuntimeProfileVerificationErrorCode,
  "unsupported"
>;

export type VerificationPanelState =
  | { kind: "verifying"; command: string; machine: string | null; slow: boolean }
  | { kind: "passed"; machine: string | null }
  | {
      kind: "failed";
      stage: string;
      machine: string | null;
      version?: string | null;
      detail?: string | null;
      serverReason?: string | null;
    }
  | { kind: "unsupported"; machine: string | null }
  | {
      kind: "error";
      code: VerificationRequestErrorCode;
      machine: string | null;
    };

/** Whether the request-layer error panel offers "Verify again". */
export function errorAllowsRetry(code: VerificationRequestErrorCode): boolean {
  return code === "network" || code === "expired" || code === "generic";
}

/** The server truncates detail to 500 chars; the UI still seals it in a
 * fixed-height scroller so a long output never grows the dialog. */
export const VERIFICATION_DETAIL_MAX_LENGTH = 500;

export function truncateVerificationDetail(
  detail: string | null | undefined,
): string | null {
  if (!detail || !detail.trim()) return null;
  return detail.length > VERIFICATION_DETAIL_MAX_LENGTH
    ? `${detail.slice(0, VERIFICATION_DETAIL_MAX_LENGTH)}…`
    : detail;
}
