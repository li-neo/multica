// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  errorAllowsRetry,
  normalizeStage,
  truncateVerificationDetail,
  tupleChanged,
  verificationSignature,
  VERIFICATION_DETAIL_MAX_LENGTH,
} from "./profile-verification";

describe("verificationSignature", () => {
  it("is order-sensitive for fixed_args", () => {
    const a = verificationSignature({
      daemonId: "daemon-1",
      runtimeType: "codex",
      commandName: "company-codex",
      fixedArgs: ["--model", "x"],
    });
    const b = verificationSignature({
      daemonId: "daemon-1",
      runtimeType: "codex",
      commandName: "company-codex",
      fixedArgs: ["x", "--model"],
    });
    expect(a).not.toEqual(b);
  });

  it("ignores nothing that the server gates on", () => {
    const base = {
      daemonId: "daemon-1",
      runtimeType: "codex",
      commandName: "company-codex",
      fixedArgs: [] as string[],
    };
    expect(verificationSignature(base)).not.toEqual(
      verificationSignature({ ...base, daemonId: "daemon-2" }),
    );
    expect(verificationSignature(base)).not.toEqual(
      verificationSignature({ ...base, runtimeType: "claude" }),
    );
    expect(verificationSignature(base)).not.toEqual(
      verificationSignature({ ...base, commandName: "other" }),
    );
  });
});

describe("tupleChanged", () => {
  it("is false for a display-name-only edit", () => {
    const tuple = {
      daemonId: "daemon-1",
      runtimeType: "codex",
      commandName: "company-codex",
      fixedArgs: ["--model", "x"],
    };
    expect(tupleChanged(tuple, { ...tuple })).toBe(false);
  });

  it("is true when the machine or command changes", () => {
    const tuple = {
      daemonId: "daemon-1",
      runtimeType: "codex",
      commandName: "company-codex",
      fixedArgs: [] as string[],
    };
    expect(tupleChanged(tuple, { ...tuple, daemonId: "daemon-2" })).toBe(true);
    expect(tupleChanged(tuple, { ...tuple, commandName: "broken" })).toBe(true);
    expect(tupleChanged(tuple, { ...tuple, fixedArgs: ["--new"] })).toBe(true);
  });
});

describe("normalizeStage", () => {
  it("keeps the v1 stages", () => {
    for (const stage of [
      "machine_offline",
      "command_not_found",
      "not_executable",
      "version_too_low",
      "timeout",
    ] as const) {
      expect(normalizeStage(stage)).toBe(stage);
    }
  });

  it("falls back to unknown for reserved or malformed stages", () => {
    expect(normalizeStage("auth_failed")).toBe("unknown");
    expect(normalizeStage("protocol_handshake_failed")).toBe("unknown");
    expect(normalizeStage(null)).toBe("unknown");
    expect(normalizeStage(undefined)).toBe("unknown");
  });
});

describe("errorAllowsRetry", () => {
  it("offers retry only for transient/expired errors", () => {
    expect(errorAllowsRetry("network")).toBe(true);
    expect(errorAllowsRetry("expired")).toBe(true);
    expect(errorAllowsRetry("generic")).toBe(true);
    expect(errorAllowsRetry("permission")).toBe(false);
    expect(errorAllowsRetry("machine_missing")).toBe(false);
  });
});

describe("truncateVerificationDetail", () => {
  it("caps the technical detail", () => {
    const long = "x".repeat(VERIFICATION_DETAIL_MAX_LENGTH + 50);
    const out = truncateVerificationDetail(long);
    expect(out).not.toBeNull();
    expect(out!.length).toBe(VERIFICATION_DETAIL_MAX_LENGTH + 1);
    expect(out!.endsWith("…")).toBe(true);
  });

  it("returns null for blank detail", () => {
    expect(truncateVerificationDetail("   ")).toBeNull();
    expect(truncateVerificationDetail(null)).toBeNull();
  });
});
