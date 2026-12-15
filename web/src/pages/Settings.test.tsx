import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { Settings } from "./Settings";
import { expectNoA11yViolations } from "../test-utils/a11y";
import { setCurrentOrgId } from "../api/orgContext";
import { ApiError } from "../api/client";

const mockApiFetch = vi.fn();

// The tab bar reads the selected workspace itself; keep its fetch out of the
// ordered API responses these tests queue.
vi.mock("../hooks/useOrganization", () => ({
  useOrganization: () => ({ orgs: [], selectedOrg: null, selectedOrgId: null, loading: false }),
}));

vi.mock("../api/client", async (importOriginal) => ({
  ...await importOriginal<typeof import("../api/client")>(),
  apiFetch: (...args: unknown[]) => mockApiFetch(...args),
}));

function renderSettings() {
  return render(
    <MemoryRouter>
      <Settings />
    </MemoryRouter>
  );
}

describe("Settings", () => {
  beforeEach(() => {
    mockApiFetch.mockReset();
    localStorage.clear();
    sessionStorage.clear();
    window.matchMedia = vi.fn().mockReturnValue({
      matches: true,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("shows loading state initially", () => {
    mockApiFetch.mockReturnValue(new Promise(() => {})); // never resolves
    renderSettings();
    expect(screen.getByText("Loading...")).toBeInTheDocument();
  });

  it("loads and displays profile", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("alice@example.com")).toBeInTheDocument();
    });
    expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
  });

  it("loads automatic transcription, prevents overlapping saves and restores a failed save", async () => {
    let rejectSave!: (error: Error) => void;
    mockApiFetch.mockImplementation((path: string, options?: { method?: string }) => {
      if (options?.method === "PATCH") return new Promise((_, reject) => { rejectSave = reject; });
      if (path === "/api/user") return Promise.resolve({ id: "alice", name: "Alice", email: "alice@example.com", autoTranscribeNewVideos: false, autoTranscribeRevision: 7 });
      if (path === "/api/videos/limits") return Promise.resolve({ transcriptionEnabled: true });
      return Promise.resolve(null);
    });
    renderSettings();
    const control = await screen.findByRole("checkbox", { name: "Automatically transcribe new videos" });
    expect(control).not.toBeChecked();
    control.focus();
    await userEvent.keyboard("[Space]");
    expect(control).toBeChecked();
    expect(control).toBeDisabled();
    expect(mockApiFetch).toHaveBeenCalledWith("/api/user/transcription-preference", {
      method: "PATCH", body: JSON.stringify({ userId: "alice", autoTranscribeNewVideos: true, autoTranscribeRevision: 7 }),
    });
    const profileReads = () => mockApiFetch.mock.calls.filter(([path, options]) => path === "/api/user" && !options?.method).length;
    rejectSave(new ApiError(400, "Invalid preference"));
    expect(await screen.findByRole("alert")).toHaveTextContent("Invalid preference");
    expect(profileReads()).toBe(1);
    expect(control).not.toBeChecked();
    expect(control).toBeEnabled();
    mockApiFetch.mockResolvedValueOnce({ autoTranscribeNewVideos: true, autoTranscribeRevision: 8 });
    await userEvent.click(control);
    expect(control).toBeChecked();
    expect(control).toBeEnabled();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("saves an opt-out from the loaded audio settings", async () => {
    mockApiFetch.mockImplementation(async (path: string) => {
      if (path === "/api/user") return { id: "alice", name: "Alice", email: "alice@example.com", autoTranscribeNewVideos: true, autoTranscribeRevision: 0 };
      if (path === "/api/user/transcription-preference") return { autoTranscribeNewVideos: false, autoTranscribeRevision: 1 };
      if (path === "/api/videos/limits") return { transcriptionEnabled: true };
      return null;
    });
    const { container } = renderSettings();
    const control = await screen.findByRole("checkbox", { name: "Automatically transcribe new videos" });
    expect(control).toBeChecked();
    await expectNoA11yViolations(container);
    await userEvent.click(control);
    expect(mockApiFetch).toHaveBeenLastCalledWith("/api/user/transcription-preference", {
      method: "PATCH", body: JSON.stringify({ userId: "alice", autoTranscribeNewVideos: false, autoTranscribeRevision: 0 }),
    });
    expect(control).not.toBeChecked();
  });

  it.each([true, false])("reads back the saved preference after losing the response (initially %s)", async (initial) => {
    let saved = initial;
    mockApiFetch.mockImplementation(async (path: string, options?: RequestInit) => {
      if (options?.method === "PATCH") {
        saved = JSON.parse(String(options.body)).autoTranscribeNewVideos;
        throw new TypeError("Connection lost after save");
      }
      if (path === "/api/user") return { id: "alice", name: "Alice", email: "alice@example.com", autoTranscribeNewVideos: saved, autoTranscribeRevision: saved === initial ? 0 : 1 };
      if (path === "/api/videos/limits") return { transcriptionEnabled: true };
      return null;
    });
    renderSettings();
    const control = await screen.findByRole("checkbox", { name: "Automatically transcribe new videos" });
    await userEvent.click(control);
    await waitFor(() => expect(control).toBeEnabled());
    expect(saved).toBe(!initial);
    expect(control).toHaveProperty("checked", saved);
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it.each([true, false])("keeps a timed-out save unconfirmed if the read precedes the commit (initially %s)", async (initial) => {
    let saved = initial;
    let commit!: () => void;
    mockApiFetch.mockImplementation(async (path: string, options?: RequestInit) => {
      if (options?.method === "PATCH") {
        const requested = JSON.parse(String(options.body)).autoTranscribeNewVideos;
        commit = () => { saved = requested; };
        throw new ApiError(504, "Gateway timeout");
      }
      if (path === "/api/user") return { id: "alice", name: "Alice", email: "alice@example.com", autoTranscribeNewVideos: saved, autoTranscribeRevision: saved === initial ? 0 : 1 };
      if (path === "/api/videos/limits") return { transcriptionEnabled: true };
      return null;
    });
    const settings = renderSettings();
    const label = { name: "Automatically transcribe new videos" };
    const control = await screen.findByRole("checkbox", label);
    await userEvent.click(control);
    expect(mockApiFetch.mock.calls.filter(([path, opts]) => path === "/api/user" && opts?.cache === "no-store")).toHaveLength(2);
    commit();
    expect(control).toBePartiallyChecked();
    expect(control).toBeDisabled();
    expect(screen.getByRole("alert")).toHaveTextContent(/couldn.t confirm/i);

    settings.unmount();
    renderSettings();
    expect(await screen.findByRole("checkbox", label)).toHaveProperty("checked", !initial);
  });

  it("shows an unknown preference when both saving and reading it back fail", async () => {
    let offline = false;
    mockApiFetch.mockImplementation(async (path: string) => {
      if (offline) throw new TypeError("Offline");
      if (path === "/api/user") return { id: "alice", name: "Alice", email: "alice@example.com", autoTranscribeNewVideos: false, autoTranscribeRevision: 0 };
      if (path === "/api/videos/limits") return { transcriptionEnabled: true };
      return null;
    });
    renderSettings();
    const control = await screen.findByRole("checkbox", { name: "Automatically transcribe new videos" });
    offline = true;
    await userEvent.click(control);
    expect(await screen.findByRole("alert")).toHaveTextContent(/couldn.t confirm/i);
    expect(control).toBePartiallyChecked();
  });

  it("omits the opt-out when an older server returns a profile without the preference", async () => {
    mockApiFetch.mockImplementation(async (path: string) => {
      if (path === "/api/user") return { name: "Alice", email: "alice@example.com" };
      if (path === "/api/videos/limits") return { transcriptionEnabled: true };
      return null;
    });
    renderSettings();
    await screen.findByDisplayValue("alice@example.com");
    expect(screen.queryByRole("checkbox", { name: "Automatically transcribe new videos" })).not.toBeInTheDocument();
  });

  it.each([true, false])("retries the same revision when reloaded before a timed-out commit (initially %s)", async (initial) => {
    let saved = initial;
    let revision = 0;
    const writes: (() => boolean)[] = [];
    mockApiFetch.mockImplementation(async (path: string, options?: RequestInit) => {
      if (options?.method === "PATCH") {
        const request = JSON.parse(String(options.body));
        const write = () => {
          if (request.autoTranscribeRevision !== revision) return false;
          saved = request.autoTranscribeNewVideos;
          revision++;
          return true;
        };
        writes.push(write);
        if (writes.length === 1) throw new ApiError(504, "Gateway timeout");
        expect(write()).toBe(true);
        return { autoTranscribeRevision: revision, autoTranscribeNewVideos: saved };
      }
      if (path === "/api/user") return { id: "alice", email: "alice@example.test", name: "Alice", autoTranscribeRevision: revision, autoTranscribeNewVideos: saved };
      if (path === "/api/videos/limits") return { transcriptionEnabled: true };
      return null;
    });
    const page = renderSettings();
    const label = { name: "Automatically transcribe new videos" };
    await userEvent.click(await screen.findByRole("checkbox", label));
    await screen.findByRole("alert");
    page.unmount();
    renderSettings();
    const recovered = await screen.findByRole("checkbox", label);
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(recovered).toBeEnabled();
    expect(recovered).toHaveProperty("checked", !initial);
    expect(writes[0]()).toBe(false);
    expect(revision).toBe(1);
    expect(saved).toBe(!initial);
  });

  function mockSettingsApi(failing: string[]) {
    mockApiFetch.mockImplementation((path: string) => {
      if (failing.includes(path)) return Promise.reject(new Error("Internal Server Error"));
      switch (path) {
        case "/api/user":
          return Promise.resolve({ name: "Alice", email: "alice@example.com" });
        case "/api/settings/notifications":
          return Promise.resolve({ notificationMode: "off" });
        case "/api/videos/limits":
          return Promise.resolve({ brandingEnabled: true });
        case "/api/settings/branding":
          return Promise.resolve({});
        case "/api/settings/billing":
          return Promise.reject(new Error("Not Found"));
        case "/api/user/identities":
          return Promise.resolve({ identities: [], hasPassword: false });
        default:
          return Promise.resolve([]);
      }
    });
  }

  it("shows a retryable error when the profile fails to load", async () => {
    mockSettingsApi(["/api/user"]);
    renderSettings();

    expect(await screen.findByRole("alert")).toHaveTextContent(/couldn't load your settings/i);

    mockSettingsApi([]);
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));

    expect(await screen.findByDisplayValue("alice@example.com")).toBeInTheDocument();
  });

  it("shows account settings when an optional request fails", async () => {
    mockSettingsApi([
      "/api/settings/api-keys",
      "/api/settings/notifications",
      "/api/videos/limits",
      "/api/settings/branding",
    ]);
    renderSettings();

    expect(await screen.findByDisplayValue("alice@example.com")).toBeInTheDocument();
    expect(screen.getByLabelText("Confirm new password")).toBeInTheDocument();
    // A section whose saved values failed to load is not shown with blank
    // defaults that a save would write back over the real values.
    expect(screen.queryByRole("heading", { name: "Webhooks" })).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Notifications")).not.toBeInTheDocument();
    expect(screen.getByText(/notification and webhook settings couldn't load/i)).toBeInTheDocument();
  });

  it("hides branding when its settings fail to load", async () => {
    mockSettingsApi(["/api/settings/branding"]);
    renderSettings();

    expect(await screen.findByDisplayValue("alice@example.com")).toBeInTheDocument();
    expect(screen.queryByText(/Editing your personal branding/)).not.toBeInTheDocument();
  });

  it("reloads settings when the selected workspace changes", async () => {
    const profileCalls = () =>
      mockApiFetch.mock.calls.filter((c) => c[0] === "/api/user").length;

    mockApiFetch.mockImplementation((path: string) => {
      switch (path) {
        case "/api/user":
          return Promise.resolve({ name: "Alice", email: "alice@example.com" });
        case "/api/settings/notifications":
          return Promise.resolve({ notificationMode: "off" });
        case "/api/videos/limits":
          return Promise.resolve({ brandingEnabled: false });
        case "/api/user/identities":
          return Promise.resolve({ identities: [], hasPassword: false });
        default:
          return Promise.resolve([]);
      }
    });

    renderSettings();
    await waitFor(() => {
      expect(profileCalls()).toBe(1);
    });

    setCurrentOrgId("org-1");

    await waitFor(() => {
      expect(profileCalls()).toBe(2);
    });
  });

  it("says which scope the branding settings edit", async () => {
    for (const [orgId, expected] of [
      ["org-1", /Editing branding for the selected workspace/],
      [null, /Editing your personal branding/],
    ] as const) {
      setCurrentOrgId(orgId);
      mockApiFetch.mockReset();
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off" })
        .mockResolvedValueOnce({ brandingEnabled: true })
        .mockResolvedValueOnce([])
        .mockResolvedValueOnce({})
        .mockRejectedValueOnce(new Error("Not Found"))
        .mockResolvedValueOnce([])
        .mockResolvedValueOnce({ identities: [], hasPassword: false });

      const { unmount } = renderSettings();
      expect(await screen.findByText(expected)).toBeInTheDocument();
      unmount();
    }
  });

  it("renders Integrations card", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Integrations")).toBeInTheDocument();
    });
    expect(screen.getByText("GitHub")).toBeInTheDocument();
    expect(screen.getByText("Jira")).toBeInTheDocument();
  });

  it("disables email field", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("alice@example.com")).toBeDisabled();
    });
  });

  it("disables save button when name is unchanged", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Save name" })).toBeDisabled();
    });
  });

  it("enables save button when name changes", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
    });

    await user.clear(screen.getByDisplayValue("Alice"));
    await user.type(screen.getByLabelText("Name"), "Bob");

    expect(screen.getByRole("button", { name: "Save name" })).toBeEnabled();
  });

  it("updates name successfully", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([]) // api-keys
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PATCH response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
    });

    await user.clear(screen.getByDisplayValue("Alice"));
    await user.type(screen.getByLabelText("Name"), "Bob");
    await user.click(screen.getByRole("button", { name: "Save name" }));

    await waitFor(() => {
      expect(screen.getByText("Name updated")).toBeInTheDocument();
    });

    expect(mockApiFetch).toHaveBeenCalledWith("/api/user", {
      method: "PATCH",
      body: JSON.stringify({ name: "Bob" }),
    });
  });

  it("shows error when name update fails", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockRejectedValueOnce(new Error("Failed to update name"));
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
    });

    await user.clear(screen.getByDisplayValue("Alice"));
    await user.type(screen.getByLabelText("Name"), "Bob");
    await user.click(screen.getByRole("button", { name: "Save name" }));

    await waitFor(() => {
      expect(screen.getByText("Failed to update name")).toBeInTheDocument();
    });
  });

  it("shows error when passwords do not match", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
    });

    await user.type(screen.getByLabelText("Current password"), "oldpass123");
    await user.type(screen.getByLabelText(/^New password/), "newpass123");
    await user.type(screen.getByLabelText("Confirm new password"), "different1");
    await user.click(screen.getByRole("button", { name: "Change password" }));

    expect(screen.getByText("Passwords do not match")).toBeInTheDocument();
  });

  it("updates password successfully", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([]) // api-keys
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PATCH response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
    });

    await user.type(screen.getByLabelText("Current password"), "oldpass123");
    await user.type(screen.getByLabelText(/^New password/), "newpass456");
    await user.type(screen.getByLabelText("Confirm new password"), "newpass456");
    await user.click(screen.getByRole("button", { name: "Change password" }));

    await waitFor(() => {
      expect(screen.getByText("Password updated")).toBeInTheDocument();
    });

    expect(mockApiFetch).toHaveBeenCalledWith("/api/user", {
      method: "PATCH",
      body: JSON.stringify({ currentPassword: "oldpass123", newPassword: "newpass456" }),
    });
  });

  it("clears password fields after successful change", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([]) // api-keys
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PATCH response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
    });

    await user.type(screen.getByLabelText("Current password"), "oldpass123");
    await user.type(screen.getByLabelText(/^New password/), "newpass456");
    await user.type(screen.getByLabelText("Confirm new password"), "newpass456");
    await user.click(screen.getByRole("button", { name: "Change password" }));

    await waitFor(() => {
      expect(screen.getByText("Password updated")).toBeInTheDocument();
    });

    expect(screen.getByLabelText("Current password")).toHaveValue("");
    expect(screen.getByLabelText(/^New password/)).toHaveValue("");
    expect(screen.getByLabelText("Confirm new password")).toHaveValue("");
  });

  it("loads and displays notification preference", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "views_and_comments" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      const select = screen.getByLabelText("Notifications") as HTMLSelectElement;
      expect(select.value).toBe("views_and_comments");
    });
  });

  it("defaults notification preference to off", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      const select = screen.getByLabelText("Notifications") as HTMLSelectElement;
      expect(select.value).toBe("off");
    });
  });

  it("updates notification preference on change", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([]) // api-keys
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PUT response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByLabelText("Notifications")).toBeInTheDocument();
    });

    await user.selectOptions(screen.getByLabelText("Notifications"), "digest");

    await waitFor(() => {
      expect(mockApiFetch).toHaveBeenCalledWith("/api/settings/notifications", {
        method: "PUT",
        body: JSON.stringify({ notificationMode: "digest" }),
      });
    });
  });

  it("shows saved confirmation after notification change", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([]) // api-keys
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PUT response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByLabelText("Notifications")).toBeInTheDocument();
    });

    await user.selectOptions(screen.getByLabelText("Notifications"), "views_only");

    await waitFor(() => {
      expect(screen.getByText("Preference saved")).toBeInTheDocument();
    });
  });

  it("shows branding section when enabled", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: true })
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce({ companyName: null, colorBackground: null, colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null })
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Branding")).toBeInTheDocument();
    });
  });

  it("hides branding section when disabled", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("alice@example.com")).toBeInTheDocument();
    });
    expect(screen.queryByText("Branding")).not.toBeInTheDocument();
  });

  it("loads existing branding settings", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: true })
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce({ companyName: "Acme Corp", colorBackground: "#112233", colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null })
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Acme Corp")).toBeInTheDocument();
    });
  });

  it("saves branding settings", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: true })
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce({ companyName: null, colorBackground: null, colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null })
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PUT response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Branding")).toBeInTheDocument();
    });

    await user.type(screen.getByPlaceholderText("SendRec"), "My Company");
    await user.click(screen.getByRole("button", { name: "Save branding" }));

    await waitFor(() => {
      expect(screen.getByText("Branding saved")).toBeInTheDocument();
    });
  });

  it("previews the branding currently in the form", async () => {
    const user = userEvent.setup();
    // Mocked by path: the preview posts the same payload the save does, and
    // asserting on call order would break the moment a request is added.
    mockApiFetch.mockImplementation((path: string, init?: { method?: string; body?: string }) => {
      switch (path) {
        case "/api/user":
          return Promise.resolve({ name: "Alice", email: "alice@example.com" });
        case "/api/settings/notifications":
          return Promise.resolve({ notificationMode: "off" });
        case "/api/videos/limits":
          return Promise.resolve({ brandingEnabled: true });
        case "/api/settings/branding":
          return Promise.resolve({ companyName: null, colorBackground: null, colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null });
        case "/api/settings/branding/preview":
          expect(init?.method).toBe("POST");
          expect(JSON.parse(init?.body ?? "{}")).toMatchObject({ companyName: "Preview Co" });
          return Promise.resolve({ previewUrl: "/branding/preview/abc123" });
        case "/api/settings/billing":
          return Promise.reject(new Error("Not Found"));
        case "/api/user/identities":
          return Promise.resolve({ identities: [], hasPassword: false });
        default:
          return Promise.resolve([]);
      }
    });
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Branding")).toBeInTheDocument();
    });

    await user.type(screen.getByPlaceholderText("SendRec"), "Preview Co");
    await user.click(screen.getByRole("button", { name: "Preview" }));

    const frame = await screen.findByTitle("Preview of a shared video page");
    expect(frame).toHaveAttribute("src", "/branding/preview/abc123");
  });

  // A preview stands for the values in the form right now. Anything that says
  // otherwise beside it — a success banner from an earlier save, a frame built
  // from branding the form no longer holds — is telling the operator something
  // untrue about the page they are looking at.
  it("drops the saved banner when previewing unsaved edits", async () => {
    const user = userEvent.setup();
    mockApiFetch.mockImplementation((path: string) => {
      switch (path) {
        case "/api/user":
          return Promise.resolve({ name: "Alice", email: "alice@example.com" });
        case "/api/settings/notifications":
          return Promise.resolve({ notificationMode: "off" });
        case "/api/videos/limits":
          return Promise.resolve({ brandingEnabled: true });
        case "/api/settings/branding":
          return Promise.resolve({ companyName: null, colorBackground: null, colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null });
        case "/api/settings/branding/preview":
          return Promise.resolve({ previewUrl: "/branding/preview/abc123" });
        case "/api/settings/billing":
          return Promise.reject(new Error("Not Found"));
        case "/api/user/identities":
          return Promise.resolve({ identities: [], hasPassword: false });
        default:
          return Promise.resolve([]);
      }
    });
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Branding")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "Save branding" }));
    await waitFor(() => {
      expect(screen.getByText("Branding saved")).toBeInTheDocument();
    });

    await user.type(screen.getByPlaceholderText("SendRec"), "Edited Co");
    await user.click(screen.getByRole("button", { name: "Preview" }));

    await screen.findByTitle("Preview of a shared video page");
    expect(screen.queryByText("Branding saved")).not.toBeInTheDocument();
  });

  it("drops the frame when a refresh fails", async () => {
    const user = userEvent.setup();
    let previewCalls = 0;
    mockApiFetch.mockImplementation((path: string) => {
      switch (path) {
        case "/api/user":
          return Promise.resolve({ name: "Alice", email: "alice@example.com" });
        case "/api/settings/notifications":
          return Promise.resolve({ notificationMode: "off" });
        case "/api/videos/limits":
          return Promise.resolve({ brandingEnabled: true });
        case "/api/settings/branding":
          return Promise.resolve({ companyName: null, colorBackground: null, colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null });
        case "/api/settings/branding/preview":
          previewCalls += 1;
          return previewCalls === 1
            ? Promise.resolve({ previewUrl: "/branding/preview/abc123" })
            : Promise.reject(new Error("Service unavailable"));
        case "/api/settings/billing":
          return Promise.reject(new Error("Not Found"));
        case "/api/user/identities":
          return Promise.resolve({ identities: [], hasPassword: false });
        default:
          return Promise.resolve([]);
      }
    });
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Branding")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "Preview" }));
    await screen.findByTitle("Preview of a shared video page");

    await user.click(screen.getByRole("button", { name: "Refresh preview" }));

    // The error belongs to the frame below it, which no longer stands for
    // anything the server agreed to render.
    await screen.findByText("Service unavailable");
    expect(screen.queryByTitle("Preview of a shared video page")).not.toBeInTheDocument();
  });

  it("drops a preview the form has moved on from", async () => {
    const user = userEvent.setup();
    mockApiFetch.mockImplementation((path: string) => {
      switch (path) {
        case "/api/user":
          return Promise.resolve({ name: "Alice", email: "alice@example.com" });
        case "/api/settings/notifications":
          return Promise.resolve({ notificationMode: "off" });
        case "/api/videos/limits":
          return Promise.resolve({ brandingEnabled: true });
        case "/api/settings/branding":
          return Promise.resolve({ companyName: "Acme Corp", colorBackground: null, colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null });
        case "/api/settings/branding/preview":
          return Promise.resolve({ previewUrl: "/branding/preview/abc123" });
        case "/api/settings/billing":
          return Promise.reject(new Error("Not Found"));
        case "/api/user/identities":
          return Promise.resolve({ identities: [], hasPassword: false });
        default:
          return Promise.resolve([]);
      }
    });
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Acme Corp")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "Preview" }));
    await screen.findByTitle("Preview of a shared video page");

    await user.click(screen.getByRole("button", { name: "Reset to defaults" }));

    expect(screen.queryByTitle("Preview of a shared video page")).not.toBeInTheDocument();
  });

  it("resets branding to defaults", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: true })
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce({ companyName: "Acme Corp", colorBackground: "#112233", colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null })
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Acme Corp")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "Reset to defaults" }));

    expect(screen.queryByDisplayValue("Acme Corp")).not.toBeInTheDocument();
  });

  it("shows API Keys section", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("API Keys")).toBeInTheDocument();
    });
  });

  it("displays existing API keys", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([
        { id: "key-1", name: "My Nextcloud", createdAt: "2026-02-16T10:00:00Z", lastUsedAt: "2026-02-16T12:00:00Z" },
        { id: "key-2", name: "", createdAt: "2026-02-15T10:00:00Z", lastUsedAt: null },
      ])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("My Nextcloud")).toBeInTheDocument();
    });
    expect(screen.getByText("Unnamed key")).toBeInTheDocument();
  });

  it("creates a new API key and shows it", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce({ id: "new-key-1", key: "sr_abc123", name: "Test Key", createdAt: "2026-02-16T10:00:00Z" });
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("API Keys")).toBeInTheDocument();
    });

    await user.type(screen.getByPlaceholderText("e.g. My Nextcloud"), "Test Key");
    await user.click(screen.getByRole("button", { name: "Create key" }));

    await waitFor(() => {
      expect(screen.getByText("sr_abc123")).toBeInTheDocument();
    });
    expect(screen.getByText("Copy this key now — it won't be shown again")).toBeInTheDocument();
    expect(screen.getByText("Test Key")).toBeInTheDocument();
  });

  it("deletes an API key", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([
        { id: "key-1", name: "My Key", createdAt: "2026-02-16T10:00:00Z", lastUsedAt: null },
      ])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // DELETE response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("My Key")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "Delete" }));

    await waitFor(() => {
      expect(screen.queryByText("My Key")).not.toBeInTheDocument();
    });

    expect(mockApiFetch).toHaveBeenCalledWith("/api/settings/api-keys/key-1", { method: "DELETE" });
  });

  it("shows custom CSS textarea when branding enabled", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: true })
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce({ companyName: null, colorBackground: null, colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null })
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Custom CSS")).toBeInTheDocument();
    });
  });

  it("includes custom CSS in save payload", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: true })
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce({ companyName: null, colorBackground: null, colorSurface: null, colorText: null, colorAccent: null, footerText: null, logoKey: null, customCss: null })
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PUT response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Custom CSS")).toBeInTheDocument();
    });

    const textarea = screen.getByPlaceholderText(/Override watch page styles/);
    fireEvent.change(textarea, { target: { value: "body { color: red; }" } });
    await user.click(screen.getByRole("button", { name: "Save branding" }));

    await waitFor(() => {
      expect(screen.getByText("Branding saved")).toBeInTheDocument();
    });

    const saveCall = mockApiFetch.mock.calls.find(
      (call: unknown[]) => call[0] === "/api/settings/branding" && (call[1] as { method: string })?.method === "PUT"
    );
    expect(saveCall).toBeDefined();
    const payload = JSON.parse((saveCall![1] as { body: string }).body);
    expect(payload.customCss).toBe("body { color: red; }");
  });

  it("shows error when API key creation fails", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockRejectedValueOnce(new Error("maximum number of API keys reached"));
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("API Keys")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "Create key" }));

    await waitFor(() => {
      expect(screen.getByText("maximum number of API keys reached")).toBeInTheDocument();
    });
  });

  it("renders Slack webhook URL input", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Slack Notifications")).toBeInTheDocument();
    });
    expect(screen.getByPlaceholderText("https://hooks.slack.com/services/...")).toBeInTheDocument();
  });

  it("saves Slack webhook URL", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PUT response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByPlaceholderText("https://hooks.slack.com/services/...")).toBeInTheDocument();
    });

    await user.type(
      screen.getByPlaceholderText("https://hooks.slack.com/services/..."),
      "https://hooks.slack.com/services/T00/B00/xxx"
    );
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(screen.getByText("Webhook URL saved")).toBeInTheDocument();
    });

    const saveCall = mockApiFetch.mock.calls.find(
      (call: unknown[]) =>
        call[0] === "/api/settings/notifications" &&
        (call[1] as { method: string })?.method === "PUT"
    );
    expect(saveCall).toBeDefined();
    const payload = JSON.parse((saveCall![1] as { body: string }).body);
    expect(payload.slackWebhookUrl).toBe("https://hooks.slack.com/services/T00/B00/xxx");
    expect(payload.notificationMode).toBe("off");
  });

  it("sends Slack test message", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: "https://hooks.slack.com/services/T00/B00/xxx" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // POST test-slack response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Send test message" })).toBeEnabled();
    });

    await user.click(screen.getByRole("button", { name: "Send test message" }));

    await waitFor(() => {
      expect(screen.getByText("Test message sent")).toBeInTheDocument();
    });

    expect(mockApiFetch).toHaveBeenCalledWith("/api/settings/notifications/test-slack", {
      method: "POST",
    });
  });

  it("shows error for invalid Slack webhook URL", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockRejectedValueOnce(new Error("Invalid webhook URL"));
    renderSettings();

    await waitFor(() => {
      expect(screen.getByPlaceholderText("https://hooks.slack.com/services/...")).toBeInTheDocument();
    });

    await user.type(
      screen.getByPlaceholderText("https://hooks.slack.com/services/..."),
      "not-a-url"
    );
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(screen.getByText("Invalid webhook URL")).toBeInTheDocument();
    });
  });

  it("clears Slack webhook URL", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: "https://hooks.slack.com/services/T00/B00/xxx" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // PUT response for clear
    renderSettings();

    await waitFor(() => {
      expect(
        screen.getByDisplayValue("https://hooks.slack.com/services/T00/B00/xxx")
      ).toBeInTheDocument();
    });

    await user.clear(screen.getByPlaceholderText("https://hooks.slack.com/services/..."));
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(screen.getByText("Webhook URL saved")).toBeInTheDocument();
    });

    const saveCall = mockApiFetch.mock.calls.find(
      (call: unknown[]) =>
        call[0] === "/api/settings/notifications" &&
        (call[1] as { method: string })?.method === "PUT"
    );
    expect(saveCall).toBeDefined();
    const payload = JSON.parse((saveCall![1] as { body: string }).body);
    expect(payload.slackWebhookUrl).toBe("");
  });

  it("shows Appearance section", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Appearance")).toBeInTheDocument();
    });
  });

  it("defaults to System theme for new users", async () => {
    localStorage.removeItem("theme");
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByRole("radio", { name: "System" })).toBeChecked();
    });
  });

  it("selects Dark theme after clicking Dark option", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByRole("radio", { name: "System" })).toBeChecked();
    });

    await user.click(screen.getByRole("radio", { name: "Dark" }));
    expect(screen.getByRole("radio", { name: "Dark" })).toBeChecked();
    expect(localStorage.getItem("theme")).toBe("dark");
  });

  it("switches to Light theme when clicked", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Appearance")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("radio", { name: "Light" }));
    expect(screen.getByRole("radio", { name: "Light" })).toBeChecked();
    expect(localStorage.getItem("theme")).toBe("light");
    expect(document.documentElement.getAttribute("data-theme")).toBe("light");
  });

  describe("Webhooks", () => {
    it("renders webhook section with URL input", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null, webhookUrl: null, webhookSecret: null })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("Webhooks")).toBeInTheDocument();
      });
      expect(screen.getByPlaceholderText("https://example.com/webhook")).toBeInTheDocument();
    });

    it("saves webhook URL and shows signing secret", async () => {
      const user = userEvent.setup();
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null, webhookUrl: null, webhookSecret: null })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
        .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
        .mockResolvedValueOnce(undefined) // viewer verification
        .mockResolvedValueOnce(undefined) // PUT notifications
        .mockResolvedValueOnce({ notificationMode: "off", webhookSecret: "whsec_abc123" }) // GET after save
        .mockResolvedValueOnce([]); // deliveries fetch triggered by savedWebhookUrl change
      renderSettings();

      await waitFor(() => {
        expect(screen.getByPlaceholderText("https://example.com/webhook")).toBeInTheDocument();
      });

      await user.type(
        screen.getByPlaceholderText("https://example.com/webhook"),
        "https://example.com/hook"
      );
      await user.click(screen.getByRole("button", { name: "Save webhook" }));

      await waitFor(() => {
        expect(screen.getByText("Saved")).toBeInTheDocument();
      });
      expect(screen.getByText("whsec_abc123")).toBeInTheDocument();

      const saveCall = mockApiFetch.mock.calls.find(
        (call: unknown[]) =>
          call[0] === "/api/settings/notifications" &&
          (call[1] as { method: string })?.method === "PUT"
      );
      expect(saveCall).toBeDefined();
      const payload = JSON.parse((saveCall![1] as { body: string }).body);
      expect(payload.webhookUrl).toBe("https://example.com/hook");
    });

    it("loads saved custom headers and sends edited ones on save", async () => {
      const user = userEvent.setup();
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({
          notificationMode: "off",
          slackWebhookUrl: null,
          webhookUrl: "https://example.com/hook",
          webhookSecret: "whsec_abc123",
          webhookHeaders: { Authorization: "Bearer old" },
        })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
        .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
        .mockResolvedValueOnce(undefined) // viewer verification
        .mockResolvedValueOnce([]) // deliveries
        .mockResolvedValueOnce(undefined) // PUT notifications
        .mockResolvedValueOnce({ notificationMode: "off", webhookSecret: "whsec_abc123" }); // GET after save
      renderSettings();

      const headers = await screen.findByLabelText("Custom headers");
      expect(headers).toHaveValue("Authorization: Bearer old");

      await user.clear(headers);
      await user.type(headers, "Authorization: Bearer new{enter}X-Api-Key:  k1 ");
      await user.click(screen.getByRole("button", { name: "Save webhook" }));

      await waitFor(() => {
        expect(screen.getByText("Saved")).toBeInTheDocument();
      });
      const saveCall = mockApiFetch.mock.calls.find(
        (call: unknown[]) =>
          call[0] === "/api/settings/notifications" &&
          (call[1] as { method: string })?.method === "PUT"
      );
      const payload = JSON.parse((saveCall![1] as { body: string }).body);
      expect(payload.webhookHeaders).toEqual({ Authorization: "Bearer new", "X-Api-Key": "k1" });
      // Mode and Slack are saved by their own form; resending them here would revert later edits.
      expect(payload).not.toHaveProperty("notificationMode");
      expect(payload).not.toHaveProperty("slackWebhookUrl");
    });

    it("rejects a custom header line without a colon", async () => {
      const user = userEvent.setup();
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null, webhookUrl: null, webhookSecret: null })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
        .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
        .mockResolvedValueOnce(undefined); // viewer verification
      renderSettings();

      await user.type(await screen.findByLabelText("Custom headers"), "Bearer abc");
      await user.click(screen.getByRole("button", { name: "Save webhook" }));

      expect(await screen.findByText('Header line "Bearer abc" must look like Name: value')).toBeInTheDocument();
      const putCall = mockApiFetch.mock.calls.find(
        (call: unknown[]) => (call[1] as { method?: string })?.method === "PUT"
      );
      expect(putCall).toBeUndefined();
    });

    it("shows deliveries table when webhook is configured", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({
          notificationMode: "off",
          slackWebhookUrl: null,
          webhookUrl: "https://example.com/hook",
          webhookSecret: "whsec_abc123",
        })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
        .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
        .mockResolvedValueOnce(undefined) // viewer verification
        .mockResolvedValueOnce([
          {
            id: "del-1",
            event: "video.viewed",
            payload: '{"event":"video.viewed"}',
            statusCode: 200,
            responseBody: "ok",
            attempt: 1,
            createdAt: "2026-02-21T10:00:00Z",
          },
          {
            id: "del-2",
            event: "video.comment.created",
            payload: '{"event":"video.comment.created"}',
            statusCode: 500,
            responseBody: "error",
            attempt: 1,
            createdAt: "2026-02-21T09:00:00Z",
          },
        ]);
      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("Recent deliveries")).toBeInTheDocument();
      });
      // Event names appear in both deliveries table and supported events list
      expect(screen.getAllByText("video.viewed").length).toBeGreaterThanOrEqual(1);
      expect(screen.getAllByText("video.comment.created").length).toBeGreaterThanOrEqual(1);
      expect(screen.getByText("200")).toBeInTheDocument();
      expect(screen.getByText("500")).toBeInTheDocument();
    });

    it("sends test webhook event", async () => {
      const user = userEvent.setup();
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({
          notificationMode: "off",
          slackWebhookUrl: null,
          webhookUrl: "https://example.com/hook",
          webhookSecret: "whsec_abc123",
        })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
        .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
        .mockResolvedValueOnce(undefined) // viewer verification
        .mockResolvedValueOnce([]) // initial deliveries fetch
        .mockResolvedValueOnce(undefined) // POST test-webhook
        .mockResolvedValueOnce([{ // refreshed deliveries
          id: "del-1",
          event: "test",
          payload: '{"event":"test"}',
          statusCode: 200,
          responseBody: "ok",
          attempt: 1,
          createdAt: "2026-02-21T10:00:00Z",
        }]);
      renderSettings();

      await waitFor(() => {
        expect(screen.getByRole("button", { name: "Send test event" })).toBeEnabled();
      });

      await user.click(screen.getByRole("button", { name: "Send test event" }));

      await waitFor(() => {
        expect(screen.getByText("Test event sent")).toBeInTheDocument();
      });

      expect(mockApiFetch).toHaveBeenCalledWith("/api/settings/notifications/test-webhook", {
        method: "POST",
      });
    });

    it("disables test button when no webhook URL saved", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null, webhookUrl: null, webhookSecret: null })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
      renderSettings();

      await waitFor(() => {
        expect(screen.getByRole("button", { name: "Send test event" })).toBeDisabled();
      });
    });

    it("shows signing secret with copy and regenerate buttons", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({
          notificationMode: "off",
          slackWebhookUrl: null,
          webhookUrl: "https://example.com/hook",
          webhookSecret: "whsec_secret123",
        })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
        .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
        .mockResolvedValueOnce(undefined) // viewer verification
        .mockResolvedValueOnce([]); // deliveries
      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("whsec_secret123")).toBeInTheDocument();
      });
      expect(screen.getByText("Signing secret")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Copy" })).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Regenerate" })).toBeInTheDocument();
    });

    it("regenerates signing secret", async () => {
      const user = userEvent.setup();
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({
          notificationMode: "off",
          slackWebhookUrl: null,
          webhookUrl: "https://example.com/hook",
          webhookSecret: "whsec_old",
        })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
        .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
        .mockResolvedValueOnce(undefined) // viewer verification
        .mockResolvedValueOnce([]) // deliveries
        .mockResolvedValueOnce({ webhookSecret: "whsec_new" }); // regenerate response
      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("whsec_old")).toBeInTheDocument();
      });

      await user.click(screen.getByRole("button", { name: "Regenerate" }));

      await waitFor(() => {
        expect(screen.getByText("whsec_new")).toBeInTheDocument();
      });
      expect(screen.getByText("Secret regenerated")).toBeInTheDocument();

      expect(mockApiFetch).toHaveBeenCalledWith("/api/settings/notifications/regenerate-webhook-secret", {
        method: "POST",
      });
    });

    it("shows supported events in collapsible section", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null, webhookUrl: null, webhookSecret: null })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("Supported events")).toBeInTheDocument();
      });
    });

    it("lists only event names the server actually sends", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off", slackWebhookUrl: null, webhookUrl: null, webhookSecret: null })
        .mockResolvedValueOnce({ brandingEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
        .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("Supported events")).toBeInTheDocument();
      });

      const dispatched = [
        "video.created",
        "video.ready",
        "video.deleted",
        "video.viewed",
        "video.comment",
        "video.cta_click",
        "video.milestone",
        "webhook.test",
      ];
      for (const name of dispatched) {
        expect(screen.getAllByText(name).length).toBeGreaterThanOrEqual(1);
      }

      const invented = [
        "video.comment.created",
        "video.reaction.created",
        "video.transcription.ready",
        "video.summary.ready",
        "video.cta.clicked",
      ];
      for (const name of invented) {
        expect(screen.queryByText(name)).not.toBeInTheDocument();
      }
    });
  });

  describe("Billing", () => {
    it("shows upgrade button for free users", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off" })
        .mockResolvedValueOnce({ maxVideosPerMonth: 25, maxVideoDurationSeconds: 300, videosUsedThisMonth: 10, brandingEnabled: false, aiEnabled: false })
        .mockResolvedValueOnce([])
        .mockResolvedValueOnce({ plan: "free", subscriptionId: null, portalUrl: null });

      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("Upgrade to Pro")).toBeInTheDocument();
      });
      expect(screen.getByText("Free")).toBeInTheDocument();
    });

    it("shows manage subscription for pro users", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off" })
        .mockResolvedValueOnce({ maxVideosPerMonth: 0, maxVideoDurationSeconds: 0, videosUsedThisMonth: 0, brandingEnabled: false, aiEnabled: false })
        .mockResolvedValueOnce([])
        .mockResolvedValueOnce({ plan: "pro", subscriptionId: "sub_123", portalUrl: "https://portal.creem.io/cust_abc" });

      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("Pro")).toBeInTheDocument();
      });
      expect(screen.getByText("Manage subscription")).toBeInTheDocument();
      expect(screen.getByText("Cancel subscription")).toBeInTheDocument();
    });

    it("names the Business plan when cancelling it", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off" })
        .mockResolvedValueOnce({ maxVideosPerMonth: 0, maxVideoDurationSeconds: 0, videosUsedThisMonth: 0, brandingEnabled: false, aiEnabled: false })
        .mockResolvedValueOnce([])
        .mockResolvedValueOnce({ plan: "business", subscriptionId: "sub_123", portalUrl: "https://portal.creem.io/cust_abc" });

      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("Cancel subscription")).toBeInTheDocument();
      });
      fireEvent.click(screen.getByText("Cancel subscription"));
      expect(screen.getByText(/Cancel your Business subscription\?/)).toBeInTheDocument();
    });

    it("hides billing section when not configured", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off" })
        .mockResolvedValueOnce({ maxVideosPerMonth: 25, maxVideoDurationSeconds: 300, videosUsedThisMonth: 10, brandingEnabled: false, aiEnabled: false })
        .mockResolvedValueOnce([])
        .mockRejectedValueOnce(new Error("Not Found")) // billing
        .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities

      renderSettings();

      await waitFor(() => {
        expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
      });
      expect(screen.queryByText("Upgrade to Pro")).not.toBeInTheDocument();
      expect(screen.queryByText("Subscription")).not.toBeInTheDocument();
    });

    it("handles upgrade button click", async () => {
      mockApiFetch
        .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
        .mockResolvedValueOnce({ notificationMode: "off" })
        .mockResolvedValueOnce({ maxVideosPerMonth: 25, maxVideoDurationSeconds: 300, videosUsedThisMonth: 10, brandingEnabled: false, aiEnabled: false })
        .mockResolvedValueOnce([])
        .mockResolvedValueOnce({ plan: "free", subscriptionId: null, portalUrl: null });

      renderSettings();

      await waitFor(() => {
        expect(screen.getByText("Upgrade to Pro")).toBeInTheDocument();
      });

      // Mock the checkout endpoint
      mockApiFetch.mockResolvedValueOnce({ checkoutUrl: "https://checkout.creem.io/test" });

      // Mock window.location
      const originalLocation = window.location;
      Object.defineProperty(window, "location", {
        writable: true,
        value: { ...originalLocation, href: "" },
      });

      await userEvent.click(screen.getByText("Upgrade to Pro"));

      await waitFor(() => {
        expect(window.location.href).toBe("https://checkout.creem.io/test");
      });

      Object.defineProperty(window, "location", {
        writable: true,
        value: originalLocation,
      });
    });
  });

  it("shows transcription language dropdown when transcription is enabled", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com", transcriptionLanguage: "auto" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false, transcriptionEnabled: true })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Default transcription language")).toBeInTheDocument();
    });
  });

  it("hides transcription section when transcription is disabled", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com", transcriptionLanguage: "auto" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false, transcriptionEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
    });
    expect(screen.queryByText("Default transcription language")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Automatically transcribe new videos")).not.toBeInTheDocument();
  });

  it("saves transcription language preference", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com", transcriptionLanguage: "auto" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false, transcriptionEnabled: true })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce({ message: "Settings updated" }); // PATCH /api/user
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Default transcription language")).toBeInTheDocument();
    });

    const select = screen.getByRole("combobox", { name: /default transcription language/i });
    await userEvent.selectOptions(select, "de");

    await waitFor(() => {
      expect(mockApiFetch).toHaveBeenCalledWith("/api/user", expect.objectContaining({
        method: "PATCH",
        body: JSON.stringify({ transcriptionLanguage: "de" }),
      }));
    });
  });

  it("renders noise reduction select when enabled", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com", noiseReduction: true })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false, transcriptionEnabled: false, noiseReductionEnabled: true })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByLabelText("Noise reduction")).toBeInTheDocument();
    });
    expect(screen.getByLabelText("Noise reduction")).toHaveValue("on");
  });

  it("hides noise reduction select when server feature disabled", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false, transcriptionEnabled: false, noiseReductionEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByDisplayValue("Alice")).toBeInTheDocument();
    });
    expect(screen.queryByLabelText("Noise reduction")).not.toBeInTheDocument();
  });

  it("changing noise reduction calls PATCH /api/user", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com", noiseReduction: true })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false, transcriptionEnabled: false, noiseReductionEnabled: true })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce({ message: "Settings updated" }); // PATCH /api/user
    renderSettings();

    await waitFor(() => {
      expect(screen.getByLabelText("Noise reduction")).toBeInTheDocument();
    });

    await userEvent.selectOptions(screen.getByLabelText("Noise reduction"), "off");

    await waitFor(() => {
      expect(mockApiFetch).toHaveBeenCalledWith("/api/user", expect.objectContaining({
        method: "PATCH",
        body: JSON.stringify({ noiseReduction: false }),
      }));
    });
  });

  it("renders Data Retention select", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com", retentionDays: 0 })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByLabelText("Auto-delete after")).toBeInTheDocument();
    });
    expect(screen.getByLabelText("Auto-delete after")).toHaveValue("0");
  });

  it("renders Data Retention with saved value", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com", retentionDays: 90 })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByLabelText("Auto-delete after")).toHaveValue("90");
    });
  });

  it("changing retention days calls PATCH /api/user", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com", retentionDays: 0 })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({ identities: [], hasPassword: false }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce({ message: "Settings updated" }); // PATCH /api/user
    renderSettings();

    await waitFor(() => {
      expect(screen.getByLabelText("Auto-delete after")).toBeInTheDocument();
    });

    await userEvent.selectOptions(screen.getByLabelText("Auto-delete after"), "30");

    await waitFor(() => {
      expect(mockApiFetch).toHaveBeenCalledWith("/api/user", expect.objectContaining({
        method: "PATCH",
        body: JSON.stringify({ retentionDays: 30 }),
      }));
    });
  });

  it("renders connected accounts card with identities", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({
        identities: [
          { provider: "google", email: "alice@gmail.com" },
          { provider: "microsoft", email: "alice@outlook.com" },
        ],
        hasPassword: true,
      }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Connected Accounts")).toBeInTheDocument();
    });
    expect(screen.getByText("Google")).toBeInTheDocument();
    expect(screen.getByText("alice@gmail.com")).toBeInTheDocument();
    expect(screen.getByText("Microsoft")).toBeInTheDocument();
    expect(screen.getByText("alice@outlook.com")).toBeInTheDocument();
  });

  it("calls DELETE API when disconnect button is clicked", async () => {
    const user = userEvent.setup();
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({
        identities: [
          { provider: "google", email: "alice@gmail.com" },
          { provider: "microsoft", email: "alice@outlook.com" },
        ],
        hasPassword: true,
      }) // identities
      .mockResolvedValueOnce(undefined) // viewer verification
      .mockResolvedValueOnce(undefined); // DELETE response
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Connected Accounts")).toBeInTheDocument();
    });

    const disconnectButtons = screen.getAllByRole("button", { name: "Disconnect" });
    expect(disconnectButtons).toHaveLength(2);

    await user.click(disconnectButtons[0]);

    await waitFor(() => {
      expect(mockApiFetch).toHaveBeenCalledWith("/api/user/identities/google", {
        method: "DELETE",
      });
    });
  });

  it("disables disconnect when only one identity and no password", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({
        identities: [{ provider: "google", email: "alice@gmail.com" }],
        hasPassword: false,
      }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Connected Accounts")).toBeInTheDocument();
    });

    expect(screen.getByRole("button", { name: "Disconnect" })).toBeDisabled();
  });

  it("enables disconnect when only one identity but has password", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found")) // billing
      .mockResolvedValueOnce([]) // integrations
      .mockResolvedValueOnce({
        identities: [{ provider: "google", email: "alice@gmail.com" }],
        hasPassword: true,
      }); // identities
    renderSettings();

    await waitFor(() => {
      expect(screen.getByText("Connected Accounts")).toBeInTheDocument();
    });

    expect(screen.getByRole("button", { name: "Disconnect" })).toBeEnabled();
  });

  it("shows the server version", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found"))
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce({ identities: [], hasPassword: false });
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue({ json: async () => ({ version: "v1.90.6" }) }),
    );
    renderSettings();

    expect(await screen.findByText("SendRec v1.90.6")).toBeInTheDocument();
  });

  it("omits the version line when the server reports none", async () => {
    mockApiFetch
      .mockResolvedValueOnce({ name: "Alice", email: "alice@example.com" })
      .mockResolvedValueOnce({ notificationMode: "off" })
      .mockResolvedValueOnce({ brandingEnabled: false })
      .mockResolvedValueOnce([])
      .mockRejectedValueOnce(new Error("Not Found"))
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce({ identities: [], hasPassword: false });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue({ json: async () => ({}) }));
    renderSettings();

    await screen.findByText("Settings");
    expect(screen.queryByTestId("server-version")).not.toBeInTheDocument();
  });
});
