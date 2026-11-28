import { useState } from "react";
import { apiFetch } from "../api/client";

interface InvoiceEmailFieldProps {
  endpoint: string;
  email: string;
}

export function InvoiceEmailField({ endpoint, email: initialEmail }: InvoiceEmailFieldProps) {
  const [saved, setSaved] = useState(initialEmail);
  const [email, setEmail] = useState(initialEmail);
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    setSaving(true);
    setMessage("");
    setError("");
    try {
      const resp = await apiFetch<{ invoiceEmail: string }>(endpoint, {
        method: "PUT",
        body: JSON.stringify({ email: email.trim() }),
      });
      const stored = resp?.invoiceEmail;
      if (!stored) {
        throw new Error("Failed to update invoice email");
      }
      setSaved(stored);
      setEmail(stored);
      setMessage(`Invoices will go to ${stored}.`);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to update invoice email");
    } finally {
      setSaving(false);
    }
  }

  return (
    <form onSubmit={handleSubmit} className="invoice-email-form">
      <div className="form-field">
        <label className="form-label" htmlFor="invoice-email">Invoice email</label>
        <input
          id="invoice-email"
          type="email"
          className="form-input"
          value={email}
          onChange={(e) => setEmail(e.target.value)}
          disabled={saving}
          maxLength={254}
          required
        />
        <p className="card-description">
          Receipts and invoices are sent here. This address can also sign in to the billing portal.
        </p>
      </div>
      <button
        type="submit"
        className="btn btn--secondary"
        disabled={saving || email.trim() === saved}
      >
        {saving ? "Saving..." : "Save"}
      </button>
      {error && <p className="status-message status-message--error">{error}</p>}
      {message && <p className="status-message status-message--success">{message}</p>}
    </form>
  );
}
