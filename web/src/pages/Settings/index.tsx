import { useEffect, useState } from "react";
import { apiFetch } from "../../api/client";
import { getCurrentOrgId, subscribeToOrgChanges } from "../../api/orgContext";
import { LimitsResponse } from "../../types/limits";
import {
  UserProfile,
  APIKeyItem,
  BrandingSettings,
  IntegrationConfig,
  LinkedIdentity,
  IdentitiesResponse,
  BillingData,
  ViewerVerification,
} from "./types";
import { BillingSection } from "./BillingSection";
import { ProfileSection } from "./ProfileSection";
import { SecuritySection } from "./SecuritySection";
import { NotificationSection } from "./NotificationSection";
import { WebhookSection } from "./WebhookSection";
import { IntegrationSection } from "./IntegrationSection";
import { BrandingSection } from "./BrandingSection";
import { ViewerVerificationSection } from "./ViewerVerificationSection";
import { SettingsTabs } from "../../components/SettingsTabs";
import { useOrganization } from "../../hooks/useOrganization";

interface LoadedState {
  profile: UserProfile;
  notificationMode: string;
  slackWebhookUrl: string;
  savedSlackUrl: string;
  webhookUrl: string;
  savedWebhookUrl: string;
  webhookSecret: string;
  webhookHeaders: Record<string, string>;
  limits: LimitsResponse | null;
  apiKeys: APIKeyItem[];
  brandingEnabled: boolean;
  branding: BrandingSettings;
  billingEnabled: boolean;
  billing: BillingData | null;
  transcriptionEnabled: boolean;
  noiseReductionEnabled: boolean;
  transcriptionLanguage: string;
  noiseReduction: boolean;
  retentionDays: number;
  integrations: IntegrationConfig[];
  ghToken: string;
  ghOwner: string;
  ghRepo: string;
  jiraBaseUrl: string;
  jiraEmail: string;
  jiraApiToken: string;
  jiraProjectKey: string;
  identities: LinkedIdentity[];
  identityHasPassword: boolean;
  notificationsLoaded: boolean;
  viewerVerification: ViewerVerification | null;
}

export function Settings() {
  const { selectedOrg } = useOrganization();
  const [loaded, setLoaded] = useState<LoadedState | null>(null);
  const [loadFailed, setLoadFailed] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [version, setVersion] = useState("");
  // Half of this page is workspace-scoped — branding above all — and the scope
  // rides on a header rather than the URL, so switching workspace has to reload
  // it or the previous scope's values stay on screen and get saved back.
  const [orgId, setOrgId] = useState(getCurrentOrgId());

  useEffect(() => subscribeToOrgChanges(() => setOrgId(getCurrentOrgId())), []);

  useEffect(() => {
    fetch("/api/health")
      .then((res) => res.json())
      .then((data: { version?: string }) => setVersion(data.version ?? ""))
      .catch(() => setVersion(""));
  }, []);

  useEffect(() => {
    async function fetchProfile() {
      const state: Partial<LoadedState> = {
        notificationMode: "off",
        slackWebhookUrl: "",
        savedSlackUrl: "",
        webhookUrl: "",
        savedWebhookUrl: "",
        webhookSecret: "",
        webhookHeaders: {},
        apiKeys: [],
        brandingEnabled: false,
        branding: {
          companyName: null, logoKey: null,
          colorBackground: null, colorSurface: null, colorText: null, colorAccent: null,
          footerText: null, customCss: null,
        },
        billingEnabled: false,
        billing: null,
        transcriptionEnabled: false,
        noiseReductionEnabled: false,
        transcriptionLanguage: "auto",
        noiseReduction: true,
        retentionDays: 0,
        integrations: [],
        ghToken: "",
        ghOwner: "",
        ghRepo: "",
        jiraBaseUrl: "",
        jiraEmail: "",
        jiraApiToken: "",
        jiraProjectKey: "",
        identities: [],
        identityHasPassword: false,
        notificationsLoaded: true,
        viewerVerification: null,
      };

      // Only the profile is essential. Every other request may fail on its
      // own without keeping the account controls out of reach.
      const result = await apiFetch<UserProfile>("/api/user").catch(() => undefined);
      if (!result) {
        setLoadFailed(true);
        return;
      }
      state.profile = result;
      if (result.transcriptionLanguage) {
        state.transcriptionLanguage = result.transcriptionLanguage;
      }
      if (result.noiseReduction !== undefined) {
        state.noiseReduction = result.noiseReduction;
      }
      if (result.retentionDays !== undefined) {
        state.retentionDays = result.retentionDays;
      }

      const [notifPrefs, limits, keys] = await Promise.all([
        apiFetch<{ notificationMode: string; slackWebhookUrl: string | null; webhookUrl: string | null; webhookSecret: string | null; webhookHeaders?: Record<string, string> }>("/api/settings/notifications").catch(() => {
          state.notificationsLoaded = false;
          return undefined;
        }),
        apiFetch<LimitsResponse>("/api/videos/limits").catch(() => undefined),
        apiFetch<APIKeyItem[]>("/api/settings/api-keys").catch(() => undefined),
      ]);
      if (notifPrefs) {
        state.notificationMode = notifPrefs.notificationMode;
        if (notifPrefs.slackWebhookUrl) {
          state.slackWebhookUrl = notifPrefs.slackWebhookUrl;
          state.savedSlackUrl = notifPrefs.slackWebhookUrl;
        }
        if (notifPrefs.webhookUrl) {
          state.webhookUrl = notifPrefs.webhookUrl;
          state.savedWebhookUrl = notifPrefs.webhookUrl;
        }
        if (notifPrefs.webhookSecret) {
          state.webhookSecret = notifPrefs.webhookSecret;
        }
        if (notifPrefs.webhookHeaders) {
          state.webhookHeaders = notifPrefs.webhookHeaders;
        }
      }
      if (keys) {
        state.apiKeys = keys;
      }
      state.limits = limits ?? null;
      if (limits?.transcriptionEnabled) {
        state.transcriptionEnabled = true;
      }
      state.noiseReductionEnabled = limits?.noiseReductionEnabled ?? false;
      if (limits?.brandingEnabled) {
        // Branding is shown only once its saved values are in, so a save
        // never writes blank defaults over them.
        const brandingData = await apiFetch<BrandingSettings>("/api/settings/branding").catch(() => null);
        if (brandingData !== null) {
          state.brandingEnabled = true;
          if (brandingData) {
            state.branding = brandingData;
          }
        }
      }

      try {
        const billingData = await apiFetch<BillingData>("/api/settings/billing");
        if (billingData) {
          state.billing = billingData;
          state.billingEnabled = true;
        }
      } catch {
        state.billingEnabled = false;
      }

      try {
        const [intgData, identityData] = await Promise.all([
          apiFetch<IntegrationConfig[]>("/api/settings/integrations").catch(() => null),
          apiFetch<IdentitiesResponse>("/api/user/identities").catch(() => null),
        ]);
        if (intgData) {
          state.integrations = intgData;
          for (const ig of intgData) {
            if (ig.provider === "github") {
              state.ghToken = ig.config.token || "";
              state.ghOwner = ig.config.owner || "";
              state.ghRepo = ig.config.repo || "";
            } else if (ig.provider === "jira") {
              state.jiraBaseUrl = ig.config.base_url || "";
              state.jiraEmail = ig.config.email || "";
              state.jiraApiToken = ig.config.api_token || "";
              state.jiraProjectKey = ig.config.project_key || "";
            }
          }
        }
        if (identityData) {
          state.identities = identityData.identities;
          state.identityHasPassword = identityData.hasPassword;
        }
      } catch { /* integrations/identities not available */ }

      try {
        state.viewerVerification = (await apiFetch<ViewerVerification>("/api/settings/viewer-verification")) ?? null;
      } catch { /* the section stays hidden */ }

      setLoaded(state as LoadedState);
    }
    setLoaded(null);
    setLoadFailed(false);
    fetchProfile();
  }, [orgId, attempt]);

  if (loadFailed) {
    return (
      <div className="page-container page-container--centered">
        <p className="error-message" role="alert">Couldn't load your settings.</p>
        <button className="btn-primary" onClick={() => setAttempt((n) => n + 1)}>Try again</button>
      </div>
    );
  }

  if (!loaded) {
    return (
      <div className="page-container page-container--centered">
        <p className="status-message status-message--success">Loading...</p>
      </div>
    );
  }

  return (
    <div className="page-container">
      <h1 className="page-title">Settings</h1>
      <SettingsTabs workspace={selectedOrg} />

      {loaded.billingEnabled && loaded.billing && (
        <BillingSection billing={loaded.billing} />
      )}

      <ProfileSection
        profile={loaded.profile}
        transcriptionEnabled={loaded.transcriptionEnabled}
        noiseReductionEnabled={loaded.noiseReductionEnabled}
        initialTranscriptionLanguage={loaded.transcriptionLanguage}
        initialNoiseReduction={loaded.noiseReduction}
        initialRetentionDays={loaded.retentionDays}
      />

      <IntegrationSection
        initialIntegrations={loaded.integrations}
        initialGhToken={loaded.ghToken}
        initialGhOwner={loaded.ghOwner}
        initialGhRepo={loaded.ghRepo}
        initialJiraBaseUrl={loaded.jiraBaseUrl}
        initialJiraEmail={loaded.jiraEmail}
        initialJiraApiToken={loaded.jiraApiToken}
        initialJiraProjectKey={loaded.jiraProjectKey}
      />

      {loaded.notificationsLoaded ? (
        <>
          <NotificationSection
            initialNotificationMode={loaded.notificationMode}
            initialSlackWebhookUrl={loaded.slackWebhookUrl}
            initialSavedSlackUrl={loaded.savedSlackUrl}
          />

          <WebhookSection
            initialNotificationMode={loaded.notificationMode}
            initialWebhookUrl={loaded.webhookUrl}
            initialSavedWebhookUrl={loaded.savedWebhookUrl}
            initialWebhookSecret={loaded.webhookSecret}
            initialWebhookHeaders={loaded.webhookHeaders}
            initialSavedSlackUrl={loaded.savedSlackUrl}
          />
        </>
      ) : (
        <p className="error-message" role="alert">
          Notification and webhook settings couldn't load. Reload the page to try again.
        </p>
      )}

      <SecuritySection
        limits={loaded.limits}
        initialApiKeys={loaded.apiKeys}
        initialIdentities={loaded.identities}
        initialIdentityHasPassword={loaded.identityHasPassword}
      />

      {loaded.viewerVerification && (
        <ViewerVerificationSection
          initial={loaded.viewerVerification}
          canManage={!selectedOrg || selectedOrg.role === "owner" || selectedOrg.role === "admin"}
        />
      )}

      {loaded.brandingEnabled && (
        <BrandingSection
          initialBranding={loaded.branding}
          limits={loaded.limits}
        />
      )}

      {version && (
        <p className="settings-version" data-testid="server-version">
          SendRec {version}
        </p>
      )}
    </div>
  );
}
