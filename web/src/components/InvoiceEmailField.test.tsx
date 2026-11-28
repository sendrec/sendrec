import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { InvoiceEmailField } from "./InvoiceEmailField";

const mockApiFetch = vi.fn();
vi.mock("../api/client", () => ({
  apiFetch: (...args: unknown[]) => mockApiFetch(...args),
}));

describe("InvoiceEmailField", () => {
  beforeEach(() => {
    mockApiFetch.mockReset();
  });

  it("shows where invoices go now", () => {
    render(<InvoiceEmailField endpoint="/api/settings/billing/invoice-email" email="owner@acme.com" />);
    expect(screen.getByLabelText("Invoice email")).toHaveValue("owner@acme.com");
  });

  it("saves a new address and shows what Creem stored", async () => {
    mockApiFetch.mockResolvedValue({ invoiceEmail: "billing@acme.com" });
    render(<InvoiceEmailField endpoint="/api/organizations/org-1/billing/invoice-email" email="owner@acme.com" />);

    const input = screen.getByLabelText("Invoice email");
    await userEvent.clear(input);
    await userEvent.type(input, "Billing@Acme.com");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    expect(mockApiFetch).toHaveBeenCalledWith("/api/organizations/org-1/billing/invoice-email", {
      method: "PUT",
      body: JSON.stringify({ email: "Billing@Acme.com" }),
    });
    expect(await screen.findByText("Invoices will go to billing@acme.com.")).toBeInTheDocument();
    expect(input).toHaveValue("billing@acme.com");
  });

  it("shows the server's error", async () => {
    mockApiFetch.mockRejectedValue(new Error("that email already belongs to another billing account"));
    render(<InvoiceEmailField endpoint="/api/settings/billing/invoice-email" email="owner@acme.com" />);

    const input = screen.getByLabelText("Invoice email");
    await userEvent.clear(input);
    await userEvent.type(input, "taken@acme.com");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    expect(await screen.findByText("that email already belongs to another billing account")).toBeInTheDocument();
  });

  it("doesn't claim success without a confirmed address", async () => {
    mockApiFetch.mockResolvedValue(undefined);
    render(<InvoiceEmailField endpoint="/api/settings/billing/invoice-email" email="owner@acme.com" />);

    const input = screen.getByLabelText("Invoice email");
    await userEvent.clear(input);
    await userEvent.type(input, "billing@acme.com");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    expect(await screen.findByText("Failed to update invoice email")).toBeInTheDocument();
    expect(screen.queryByText(/Invoices will go to/)).not.toBeInTheDocument();
  });

  it("locks the field while saving", async () => {
    let resolve: (v: unknown) => void = () => {};
    mockApiFetch.mockReturnValue(new Promise((r) => { resolve = r; }));
    render(<InvoiceEmailField endpoint="/api/settings/billing/invoice-email" email="owner@acme.com" />);

    const input = screen.getByLabelText("Invoice email");
    await userEvent.clear(input);
    await userEvent.type(input, "billing@acme.com");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    expect(input).toBeDisabled();
    resolve({ invoiceEmail: "billing@acme.com" });
    expect(await screen.findByText("Invoices will go to billing@acme.com.")).toBeInTheDocument();
    expect(input).toBeEnabled();
  });

  it("disables Save until the address changes", () => {
    render(<InvoiceEmailField endpoint="/api/settings/billing/invoice-email" email="owner@acme.com" />);
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });
});
