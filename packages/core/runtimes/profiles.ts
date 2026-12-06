import { useCallback } from "react";
import { queryOptions, useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";
import { ApiError } from "../api";
import type {
  CreateRuntimeProfileRequest,
  CreateRuntimeProfileVerificationRequest,
  RuntimeProfile,
  RuntimeProfileVerification,
  UpdateRuntimeProfileRequest,
} from "../types/agent";
import { runtimeKeys } from "./queries";

// Query keys for the workspace-scoped custom runtime profile catalog. Kept
// separate from `runtimeKeys` (which key the registered runtime *instances*)
// because the two resources invalidate on different events — but a profile
// delete removes its registered instances and can unbind their agents, so it
// must also invalidate the instance list; the mutations below touch both.
export const runtimeProfileKeys = {
  all: (wsId: string) => ["runtime-profiles", wsId] as const,
  list: (wsId: string) => [...runtimeProfileKeys.all(wsId), "list"] as const,
  detail: (wsId: string, profileId: string) =>
    [...runtimeProfileKeys.all(wsId), "detail", profileId] as const,
};

export function runtimeProfileListOptions(wsId: string) {
  return queryOptions({
    queryKey: runtimeProfileKeys.list(wsId),
    queryFn: () => api.listRuntimeProfiles(wsId),
  });
}

export function useCreateRuntimeProfile(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (body: CreateRuntimeProfileRequest) =>
      api.createRuntimeProfile(wsId, body),
    onSettled: () => {
      qc.invalidateQueries({ queryKey: runtimeProfileKeys.all(wsId) });
    },
  });
}

export function useUpdateRuntimeProfile(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({
      profileId,
      patch,
    }: {
      profileId: string;
      patch: UpdateRuntimeProfileRequest;
    }) => api.updateRuntimeProfile(wsId, profileId, patch),
    onSettled: () => {
      qc.invalidateQueries({ queryKey: runtimeProfileKeys.all(wsId) });
      // A rename / visibility change can affect how the runtime list
      // labels bound instances; refresh that too.
      qc.invalidateQueries({ queryKey: runtimeKeys.all(wsId) });
    },
  });
}

export function useDeleteRuntimeProfile(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (profileId: string) => api.deleteRuntimeProfile(wsId, profileId),
    onSettled: () => {
      qc.invalidateQueries({ queryKey: runtimeProfileKeys.all(wsId) });
      // The strict DELETE refuses (409) while agents are bound, but once it
      // succeeds the bound-instance picture may change — keep the runtime
      // list in sync.
      qc.invalidateQueries({ queryKey: runtimeKeys.all(wsId) });
    },
  });
}

// The server returns a 409 with a machine-readable code when a delete is
// refused because active agents are still bound to the profile. We surface
// the server's human-readable message verbatim so the confirm dialog can
// explain the refusal without re-deriving it. Non-409s and unrelated codes
// collapse to `null` so callers fall through to the generic error path.
export interface RuntimeProfileBoundConflict {
  message: string;
}

export function parseRuntimeProfileBoundConflict(
  err: unknown,
): RuntimeProfileBoundConflict | null {
  if (!(err instanceof ApiError)) return null;
  if (err.status !== 409) return null;
  const body = err.body;
  const fallback = err.message;
  if (body && typeof body === "object") {
    const record = body as Record<string, unknown>;
    const message =
      typeof record.message === "string" && record.message.trim()
        ? record.message
        : typeof record.error === "string" && record.error.trim()
          ? record.error
          : fallback;
    return { message };
  }
  return { message: fallback };
}

export type { RuntimeProfile };

// ---------------------------------------------------------------------------
// Pre-create runtime-profile verification (NEOL-14)
// ---------------------------------------------------------------------------

/**
 * Request-layer failures, kept distinct from daemon probe stages: these mean
 * "the verification could not even run", and the dialog shows a different
 * panel (retry may or may not be meaningful).
 */
export type RuntimeProfileVerificationErrorCode =
  | "unsupported"
  | "network"
  | "permission"
  | "machine_missing"
  | "expired"
  | "generic";

export class RuntimeProfileVerificationError extends Error {
  readonly code: RuntimeProfileVerificationErrorCode;
  readonly machineName: string | null;
  readonly daemonId: string | null;

  constructor(
    code: RuntimeProfileVerificationErrorCode,
    message: string,
    options?: { machineName?: string | null; daemonId?: string | null },
  ) {
    super(message);
    this.name = "RuntimeProfileVerificationError";
    this.code = code;
    this.machineName = options?.machineName ?? null;
    this.daemonId = options?.daemonId ?? null;
  }
}

function serverErrorCode(err: unknown): string | null {
  if (!(err instanceof ApiError) || !err.body || typeof err.body !== "object") {
    return null;
  }
  const code = (err.body as Record<string, unknown>).code;
  return typeof code === "string" ? code : null;
}

function serverErrorString(err: unknown, key: string): string | null {
  if (!(err instanceof ApiError) || !err.body || typeof err.body !== "object") {
    return null;
  }
  const value = (err.body as Record<string, unknown>)[key];
  return typeof value === "string" && value.trim() ? value : null;
}

function mapVerificationRequestError(err: unknown): RuntimeProfileVerificationError {
  const code = serverErrorCode(err);
  const machineName = serverErrorString(err, "machine_name");
  const daemonId = serverErrorString(err, "daemon_id");
  const message = err instanceof Error && err.message ? err.message : "verification failed";

  if (code === "daemon_verification_unsupported") {
    return new RuntimeProfileVerificationError("unsupported", message, { machineName, daemonId });
  }
  if (code === "runtime_profile_machine_unresolved") {
    return new RuntimeProfileVerificationError("machine_missing", message, { machineName, daemonId });
  }
  if (code === "runtime_profile_verification_required") {
    return new RuntimeProfileVerificationError("expired", message, { machineName, daemonId });
  }
  if (err instanceof ApiError && (err.status === 403 || err.status === 404)) {
    return new RuntimeProfileVerificationError("permission", message, { machineName, daemonId });
  }
  if (err instanceof ApiError) {
    return new RuntimeProfileVerificationError("generic", message, { machineName, daemonId });
  }
  return new RuntimeProfileVerificationError("network", message, { machineName, daemonId });
}

function abortError(): Error {
  const err = new Error("verification aborted");
  err.name = "AbortError";
  return err;
}

function sleepWithSignal(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(abortError());
      return;
    }
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(abortError());
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

export interface VerifyRuntimeProfileOptions {
  signal?: AbortSignal;
  /** Poll cadence while the record is pending/running. */
  pollIntervalMs?: number;
  /** Client-side fallback when the server never reports a terminal state. */
  timeoutMs?: number;
}

const DEFAULT_VERIFY_POLL_INTERVAL_MS = 1000;
const DEFAULT_VERIFY_TIMEOUT_MS = 35_000;

/**
 * Starts a verification and polls until it reaches a terminal state. Daemon
 * failures (command_not_found, machine_offline, timeout, …) are returned as a
 * failed record so the dialog can render the stage panel; only request-layer
 * failures throw {@link RuntimeProfileVerificationError}.
 */
export async function verifyRuntimeProfileCommand(
  wsId: string,
  body: CreateRuntimeProfileVerificationRequest,
  options: VerifyRuntimeProfileOptions = {},
): Promise<RuntimeProfileVerification> {
  const pollIntervalMs = options.pollIntervalMs ?? DEFAULT_VERIFY_POLL_INTERVAL_MS;
  const deadline = Date.now() + (options.timeoutMs ?? DEFAULT_VERIFY_TIMEOUT_MS);

  let current: RuntimeProfileVerification;
  try {
    current = await api.createRuntimeProfileVerification(wsId, body);
  } catch (err) {
    throw mapVerificationRequestError(err);
  }

  while (current.status === "pending" || current.status === "running") {
    if (Date.now() >= deadline) {
      return {
        ...current,
        status: "failed",
        stage: "timeout",
        reason: null,
        detail: null,
        completed_at: new Date().toISOString(),
      };
    }
    await sleepWithSignal(pollIntervalMs, options.signal);
    try {
      current = await api.getRuntimeProfileVerification(wsId, current.id);
    } catch (err) {
      throw mapVerificationRequestError(err);
    }
  }
  return current;
}

/**
 * Callback-stable wrapper used by the shared `RuntimeProfilesDialog`. Polls in
 * the background while the dialog owns the verifying state.
 */
export function useVerifyRuntimeProfile(wsId: string) {
  return useCallback(
    (
      body: CreateRuntimeProfileVerificationRequest,
      options?: VerifyRuntimeProfileOptions,
    ) => verifyRuntimeProfileCommand(wsId, body, options),
    [wsId],
  );
}
