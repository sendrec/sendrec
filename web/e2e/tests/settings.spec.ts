import { test, expect, type Locator, type Page } from "@playwright/test";
import { TEST_USER, loginViaAPI } from "../helpers/auth";

async function openBranding(page: Page) {
  await page.route("**/api/videos/limits", route => route.fulfill({ json: { brandingEnabled: true } }));
  await page.route("**/api/settings/branding", route => route.fulfill({ json: {} }));
  await page.goto("/settings");
}

async function expectInlineCaption(control: Locator) {
  await expect(control).toBeVisible();
  const aligned = await control.evaluate(input => {
    const text = document.createRange();
    text.selectNodeContents(input.closest("label")!);
    text.setStartAfter(input);
    const caption = text.getBoundingClientRect();
    const box = input.getBoundingClientRect();
    return box.right <= caption.left && box.top < caption.bottom && caption.top < box.bottom;
  });
  expect(aligned).toBe(true);
}

test.describe("Settings", () => {
  test.beforeEach(async ({ page }) => {
    await loginViaAPI(page);
  });

  test("settings page loads with user profile", async ({ page }) => {
    await page.goto("/settings");
    await expect(page.locator(`input[value="${TEST_USER.name}"]`)).toBeVisible({
      timeout: 5000,
    });
    await expect(
      page.locator(`input[value="${TEST_USER.email}"]`)
    ).toBeVisible();
  });

  test("automatic transcription checkbox sits beside its label", async ({ page }) => {
    await page.route("**/api/videos/limits", route =>
      route.fulfill({ json: { transcriptionEnabled: true } })
    );
    await page.goto("/settings");
    const checkbox = page.getByRole("checkbox", { name: "Automatically transcribe new videos" });
    for (const width of [1280, 375]) {
      await page.setViewportSize({ width, height: 800 });
      await expectInlineCaption(checkbox);
    }
  });

  test("uploading and hiding the logo have separate click targets", async ({ page }) => {
    await openBranding(page);
    const [chooser] = await Promise.all([
      page.waitForEvent("filechooser"),
      page.getByText("Upload logo (PNG or SVG, max 512KB)", { exact: true }).click(),
    ]);
    expect(await chooser.element().getAttribute("type")).toBe("file");
    await page.getByRole("button", { name: "Hide logo" }).click({ timeout: 3000 });
    await expect(page.getByText("Logo hidden", { exact: true })).toBeVisible();
  });

  test("theme and recording choices receive clicks across their labels", async ({ page }) => {
    await page.goto("/settings");
    for (const width of [1280, 375]) {
      await page.setViewportSize({ width, height: 800 });
      for (const name of ["Theme preference", "Recording mode"]) {
        const group = page.getByRole("group", { name, exact: true });
        await expect(group.getByRole("radio")).toHaveCount(3);
        for (const label of await group.locator("label").all()) {
          await label.click({ position: { x: 8, y: 8 }, timeout: 3000 });
          await expect(label.getByRole("radio")).toBeChecked();
        }
      }
    }
  });

  test("workspace SSO radios sit beside their captions", async ({ page }) => {
    const org = { id: "layout-test", name: "Example", slug: "example", role: "owner", subscriptionPlan: "business" };
    await page.addInitScript(id => localStorage.setItem("sendrec-org-id", id), org.id);
    await page.route("**/api/organizations", route => route.fulfill({ json: [org] }));
    await page.route(`**/api/organizations/${org.id}`, route => route.fulfill({ json: org }));
    await page.route(`**/api/organizations/${org.id}/members`, route => route.fulfill({ json: [] }));
    await page.goto(`/organizations/${org.id}/settings`);
    for (const width of [1280, 375]) {
      await page.setViewportSize({ width, height: 800 });
      for (const name of ["OIDC", "SAML"]) {
        await expectInlineCaption(page.getByRole("radio", { name, exact: true }));
      }
    }
  });

  test("branding swatches leave room for their color samples", async ({ page }) => {
    await openBranding(page);
    const swatches = page.locator('input[type="color"]');
    await expect(swatches).toHaveCount(4);
    for (const swatch of await swatches.all()) {
      await expect(swatch).toHaveCSS("padding", "0px");
    }
  });

  test("settings captions focus their fields", async ({ page }) => {
    await openBranding(page);
    async function checkCaptions(container: Locator, names: string[]) {
      for (const name of names) {
        await container.getByText(name, { exact: true }).click();
        await expect(container.getByLabel(name, { exact: true })).toBeFocused();
      }
    }
    await checkCaptions(page.locator("main"), ["Company name", "Footer text", "Custom CSS", "Slack webhook URL", "Webhook URL", "Label"]);
    const integrations = page.locator(".settings-section").filter({ has: page.getByRole("heading", { name: "Integrations" }) });
    await integrations.getByText("GitHub", { exact: true }).click();
    await checkCaptions(integrations, ["Personal access token", "Owner", "Repository"]);
    await integrations.getByText("Jira", { exact: true }).click();
    await checkCaptions(integrations, ["Jira URL", "Email", "API Token", "Project Key"]);
  });
});
