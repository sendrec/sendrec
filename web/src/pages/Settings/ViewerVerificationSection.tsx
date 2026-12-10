import { useState } from "react";
import { apiFetch } from "../../api/client";
import type { ViewerVerification } from "./types";

interface ViewerVerificationSectionProps {
  initial: ViewerVerification;
  canManage: boolean;
}

export function ViewerVerificationSection({ initial, canManage }: ViewerVerificationSectionProps) {
  const [enabled, setEnabled] = useState(initial.enabled);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  // Turning it off always works, so a workspace that lost its plan or its mail
  // server can still stop asking viewers for codes.
  const disabled = saving || !canManage || (!enabled && !initial.available);

  async function handleToggle() {
    const next = !enabled;
    setEnabled(next);
    setSaving(true);
    setError("");
    try {
      await apiFetch("/api/settings/viewer-verification", {
        method: "PUT",
        body: JSON.stringify({ enabled: next }),
      });
    } catch (err) {
      setEnabled(!next);
      setError(err instanceof Error ? err.message : "Failed to save");
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="card settings-section">
      <h2>Viewer email verification</h2>
      <p className="card-description">
        Viewers of email-gated videos and playlists confirm their address with a 6-digit code we email them, so every
        address in your viewer list is real. Applies to existing and new gated videos in this workspace.
      </p>
      <div className="form-field" style={{ flexDirection: "row", alignItems: "center", justifyContent: "space-between" }}>
        <span className="form-label" id="viewer-verification-label" style={{ margin: 0 }}>Verify viewer emails</span>
        <button
          type="button"
          className={`toggle-track${enabled ? " active" : ""}`}
          onClick={handleToggle}
          role="switch"
          aria-checked={enabled}
          aria-labelledby="viewer-verification-label"
          disabled={disabled}
        >
          <span className="toggle-thumb" />
        </button>
      </div>
      {!canManage && <p className="form-hint">Only a workspace owner or admin can change this.</p>}
      {canManage && initial.unavailable === "plan" && (
        <p className="form-hint">Available on Pro and Business plans.</p>
      )}
      {canManage && initial.unavailable === "email" && (
        <p className="form-hint">This server can't send email, so viewers couldn't receive a code.</p>
      )}
      {error && <p className="status-message status-message--error">{error}</p>}
    </div>
  );
}
