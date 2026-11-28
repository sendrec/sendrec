import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { BillingSection } from "./BillingSection";
import type { BillingData } from "./types";

function canceled(plan: string): BillingData {
  return { plan, subscriptionId: "sub_1", subscriptionStatus: "canceled", portalUrl: null };
}

// A canceled subscription keeps its plan's features until the period ends:
// the message names that plan, not always Pro.
describe("BillingSection, canceled", () => {
  it.each([
    ["pro", "Pro"],
    ["business", "Business"],
  ])("names the %s plan", (plan, label) => {
    render(<BillingSection billing={canceled(plan)} />);
    expect(screen.getByText(/subscription has been canceled/)).toHaveTextContent(
      `You have access to ${label} features until the end of your billing period.`,
    );
  });
});

describe("BillingSection, invoice email", () => {
  it("offers to change where invoices go once Creem has an address", () => {
    render(
      <BillingSection
        billing={{ plan: "pro", subscriptionId: "sub_1", subscriptionStatus: "active", portalUrl: null, invoiceEmail: "owner@acme.com" }}
      />,
    );
    expect(screen.getByLabelText("Invoice email")).toHaveValue("owner@acme.com");
  });

  it("tells free users invoices go to the checkout email", () => {
    render(<BillingSection billing={{ plan: "free", subscriptionId: null, subscriptionStatus: null, portalUrl: null, invoiceEmail: null }} />);
    expect(screen.getByText("Receipts and invoices go to the email you enter at checkout.")).toBeInTheDocument();
    expect(screen.queryByLabelText("Invoice email")).not.toBeInTheDocument();
  });
});
