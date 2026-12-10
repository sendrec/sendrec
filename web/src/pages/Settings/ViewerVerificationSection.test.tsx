import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ViewerVerificationSection } from "./ViewerVerificationSection";

const mockApiFetch = vi.fn();

vi.mock("../../api/client", () => ({
  apiFetch: (...args: unknown[]) => mockApiFetch(...args),
}));

describe("ViewerVerificationSection", () => {
  beforeEach(() => mockApiFetch.mockReset());

  it("turns verification on for the workspace", async () => {
    mockApiFetch.mockResolvedValueOnce(undefined);
    render(<ViewerVerificationSection initial={{ enabled: false, available: true }} canManage />);

    await userEvent.click(screen.getByRole("switch", { name: "Verify viewer emails" }));

    expect(mockApiFetch).toHaveBeenCalledWith("/api/settings/viewer-verification", {
      method: "PUT",
      body: JSON.stringify({ enabled: true }),
    });
    expect(screen.getByRole("switch", { name: "Verify viewer emails" })).toHaveAttribute("aria-checked", "true");
  });

  it("reverts and shows the server's reason when saving fails", async () => {
    mockApiFetch.mockRejectedValueOnce(new Error("email delivery isn't configured on this server"));
    render(<ViewerVerificationSection initial={{ enabled: false, available: true }} canManage />);

    await userEvent.click(screen.getByRole("switch", { name: "Verify viewer emails" }));

    await waitFor(() =>
      expect(screen.getByRole("switch", { name: "Verify viewer emails" })).toHaveAttribute("aria-checked", "false"),
    );
    expect(screen.getByText("email delivery isn't configured on this server")).toBeInTheDocument();
  });

  it("explains a plan upgrade instead of offering the switch on Free", () => {
    render(<ViewerVerificationSection initial={{ enabled: false, available: false, unavailable: "plan" }} canManage />);
    expect(screen.getByRole("switch", { name: "Verify viewer emails" })).toBeDisabled();
    expect(screen.getByText(/Pro and Business plans/)).toBeInTheDocument();
  });

  it("still lets a downgraded workspace turn it off", () => {
    render(<ViewerVerificationSection initial={{ enabled: true, available: false, unavailable: "plan" }} canManage />);
    expect(screen.getByRole("switch", { name: "Verify viewer emails" })).toBeEnabled();
  });

  it("is read-only for workspace members who can't manage it", () => {
    render(<ViewerVerificationSection initial={{ enabled: true, available: true }} canManage={false} />);
    expect(screen.getByRole("switch", { name: "Verify viewer emails" })).toBeDisabled();
    expect(screen.getByText(/owner or admin/)).toBeInTheDocument();
  });
});
