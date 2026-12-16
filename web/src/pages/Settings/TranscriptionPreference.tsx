import { useEffect, useState } from "react";
import { ApiError, apiFetch } from "../../api/client";
import type { UserProfile } from "./types";

interface Preference {
  autoTranscribeNewVideos: boolean;
  autoTranscribeRevision: number;
}

interface Save extends Preference {
  replay: boolean;
}

function isPreference(value: unknown): value is Preference {
  return typeof value === "object" && value !== null
    && "autoTranscribeNewVideos" in value && typeof value.autoTranscribeNewVideos === "boolean"
    && "autoTranscribeRevision" in value && typeof value.autoTranscribeRevision === "number"
    && Number.isSafeInteger(value.autoTranscribeRevision) && value.autoTranscribeRevision >= 0;
}

export function TranscriptionPreference({ profile }: { profile: UserProfile }) {
  const key = `sendrec.transcription-save.${profile.id}`;
  const [pending, setPending] = useState<Save | null | undefined>(() => {
    try {
      const raw = sessionStorage.getItem(key);
      if (raw === null) return null;
      const value: unknown = JSON.parse(raw);
      return isPreference(value) ? { ...value, replay: true } : undefined;
    } catch {
      return undefined;
    }
  });
  const [confirmed, setConfirmed] = useState<Preference | null>(isPreference(profile) ? profile : null);
  const [uncertain, setUncertain] = useState(Boolean(pending));
  const [error, setError] = useState("");
  const available = !!profile.id && confirmed !== null;

  useEffect(() => {
    if (!pending || !profile.id || !isPreference(profile)) return;
    const request = pending;
    let active = true;
    const finish = (value: Preference, message: string) => {
      if (!active) return;
      // The preference remains scoped to this account if storage access changes during the save.
      try { sessionStorage.removeItem(key); } catch { /* storage became unavailable */ }
      setConfirmed(value);
      setUncertain(false);
      setError(message);
      setPending(null);
    };
    const reconcile = (value: unknown) => {
      if (!isPreference(value) || value.autoTranscribeRevision <= request.autoTranscribeRevision) return false;
      finish(value, value.autoTranscribeNewVideos === request.autoTranscribeNewVideos ? "" : "This preference changed in another session. Review it before trying again.");
      return true;
    };
    async function save() {
      if (reconcile(profile)) return;
      try {
        const result = await apiFetch<Preference>("/api/user/transcription-preference", {
          method: "PATCH",
          body: JSON.stringify({ userId: profile.id, autoTranscribeNewVideos: request.autoTranscribeNewVideos, autoTranscribeRevision: request.autoTranscribeRevision }),
        });
        if (reconcile(result)) return;
      } catch (err) {
        if (!request.replay && err instanceof ApiError && [400, 401, 403].includes(err.status)) {
          finish({ autoTranscribeNewVideos: !request.autoTranscribeNewVideos, autoTranscribeRevision: request.autoTranscribeRevision }, err.message);
          return;
        }
      }
      if (!active) return;
      const latest = await apiFetch<UserProfile>("/api/user", { cache: "no-store" }).catch(() => undefined);
      if (latest?.id === profile.id && reconcile(latest)) return;
      if (active) {
        setUncertain(true);
        setError("Couldn't confirm your transcription preference. Reload Settings to check it.");
      }
    }
    void save();
    return () => { active = false; };
  }, [key, pending, profile]);

  function change(enabled: boolean) {
    if (!available || pending !== null) return;
    const value = { autoTranscribeNewVideos: enabled, autoTranscribeRevision: confirmed.autoTranscribeRevision };
    try {
      sessionStorage.setItem(key, JSON.stringify(value));
    } catch {
      setError("Allow session storage to save this preference.");
      return;
    }
    setError("");
    setPending({ ...value, replay: false });
  }

  const unknown = uncertain || !available || pending === undefined;
  return (
    <div className="form-field">
      <label className="form-label choice-label">
        <input
          type="checkbox"
          checked={pending?.autoTranscribeNewVideos ?? confirmed?.autoTranscribeNewVideos ?? false}
          ref={(input) => { if (input) input.indeterminate = unknown; }}
          disabled={unknown || pending !== null}
          aria-describedby="auto-transcribe-hint"
          onChange={event => change(event.target.checked)}
        />
        {" "}Automatically transcribe new videos
      </label>
      <p id="auto-transcribe-hint" className="form-hint">
        Turn this off to skip captions and AI summaries for new recordings and uploads. You can still transcribe a video later.
      </p>
      {(error || !available || pending === undefined) && (
        <p className="error-message" role="alert">{error || "Couldn't confirm your transcription preference. Reload Settings to check it."}</p>
      )}
    </div>
  );
}
