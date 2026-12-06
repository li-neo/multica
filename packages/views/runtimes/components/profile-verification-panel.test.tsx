// @vitest-environment jsdom

import { describe, expect, it, vi } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import { I18nProvider } from "@multica/core/i18n/react";
import enRuntimes from "../../locales/en/runtimes.json";
import { ProfileVerificationPanel } from "./profile-verification-panel";
import type { VerificationPanelState } from "./profile-verification";

const TEST_RESOURCES = { en: { runtimes: enRuntimes } };

function renderPanel(
  state: VerificationPanelState,
  overrides: Partial<{
    mode: "create" | "edit";
    onRetry: () => void;
    onContinueAnyway: () => void;
  }> = {},
) {
  const onRetry = overrides.onRetry ?? vi.fn();
  const onContinueAnyway = overrides.onContinueAnyway ?? vi.fn();
  render(
    <I18nProvider locale="en" resources={TEST_RESOURCES}>
      <ProfileVerificationPanel
        state={state}
        mode={overrides.mode ?? "create"}
        command="company-codex"
        onRetry={onRetry}
        onContinueAnyway={onContinueAnyway}
      />
    </I18nProvider>,
  );
  return { onRetry, onContinueAnyway };
}

describe("ProfileVerificationPanel", () => {
  it("verifying names the command and machine and announces itself", () => {
    renderPanel({ kind: "verifying", command: "company-codex", machine: "Test Host", slow: false });
    const status = screen.getByRole("status");
    expect(status.getAttribute("aria-live")).toBe("polite");
    expect(screen.getByText("Verifying company-codex...")).toBeTruthy();
    expect(screen.getByText(/Waiting for Test Host to respond/)).toBeTruthy();
  });

  it("a failed stage renders the localized title, machine and reason with retry", () => {
    const { onRetry } = renderPanel({
      kind: "failed",
      stage: "command_not_found",
      machine: "Test Host",
      detail: "exec: company-codex: not found",
    });
    expect(screen.getByRole("alert")).toBeTruthy();
    expect(screen.getByText("Command not found")).toBeTruthy();
    expect(screen.getByText(/Machine · Test Host/)).toBeTruthy();
    expect(screen.getByText(/couldn't find company-codex on Test Host/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Verify again" }));
    expect(onRetry).toHaveBeenCalledTimes(1);
  });

  it("an unknown stage falls back to the generic failure copy", () => {
    renderPanel({ kind: "failed", stage: "auth_failed", machine: null });
    expect(screen.getByText("Verification failed")).toBeTruthy();
    expect(screen.getAllByText(/Target machine/).length).toBeGreaterThan(0);
  });

  it("the unsupported panel offers the explicit continue", () => {
    const { onContinueAnyway } = renderPanel(
      { kind: "unsupported", machine: "Old Host" },
      { mode: "edit" },
    );
    expect(screen.getByText("This machine can't verify commands")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Save anyway" }));
    expect(onContinueAnyway).toHaveBeenCalledTimes(1);
  });

  it("a permission error has no retry action", () => {
    renderPanel({ kind: "error", code: "permission", machine: null });
    expect(screen.getByText(/don't have permission/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Verify again" })).toBeNull();
  });

  it("a network error offers retry", () => {
    const { onRetry } = renderPanel({ kind: "error", code: "network", machine: "Test Host" });
    fireEvent.click(screen.getByRole("button", { name: "Verify again" }));
    expect(onRetry).toHaveBeenCalledTimes(1);
  });
});
