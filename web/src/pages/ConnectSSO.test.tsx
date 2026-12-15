import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { ConnectSSO } from "./ConnectSSO";
import { expectNoA11yViolations } from "../test-utils/a11y";

const mockNavigate = vi.fn();
vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual("react-router-dom");
  return { ...actual, useNavigate: () => mockNavigate };
});

const { mockApiFetch, mockSetAccessToken } = vi.hoisted(() => ({
  mockApiFetch: vi.fn(),
  mockSetAccessToken: vi.fn(),
}));
vi.mock("../api/client", () => ({
  apiFetch: (...args: unknown[]) => mockApiFetch(...args),
  setAccessToken: (...args: unknown[]) => mockSetAccessToken(...args),
}));

function renderPage() {
  return render(
    <MemoryRouter>
      <ConnectSSO />
    </MemoryRouter>
  );
}

describe("ConnectSSO", () => {
  beforeEach(() => {
    mockApiFetch.mockReset();
    mockSetAccessToken.mockReset();
    mockNavigate.mockReset();
  });

  it("names the workspace and account, then signs in with the password", async () => {
    mockApiFetch.mockResolvedValueOnce({ email: "jane@example.com", workspace: "Acme" });
    const { container } = renderPage();

    expect(await screen.findByText(/connect single sign-on for Acme/i)).toBeInTheDocument();
    expect(screen.getByLabelText("Email")).toHaveValue("jane@example.com");
    expect(screen.getByLabelText("Email")).toHaveAttribute("readonly");
    await expectNoA11yViolations(container);

    mockApiFetch.mockResolvedValueOnce({ accessToken: "token-1" });
    await userEvent.type(screen.getByLabelText("Password"), "password123");
    await userEvent.click(screen.getByRole("button", { name: "Connect and sign in" }));

    expect(mockApiFetch).toHaveBeenLastCalledWith("/api/auth/sso/link", {
      method: "POST",
      body: JSON.stringify({ password: "password123" }),
    });
    expect(mockSetAccessToken).toHaveBeenCalledWith("token-1");
    expect(mockNavigate).toHaveBeenCalledWith("/");
  });

  it("sends an expired sign-in back to the login page", async () => {
    mockApiFetch.mockRejectedValueOnce(new Error("this sign-in has expired"));
    renderPage();

    expect(await screen.findByText("this sign-in has expired")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Back to sign in" })).toHaveAttribute("href", "/login");
    expect(screen.queryByLabelText("Password")).not.toBeInTheDocument();
  });
});
