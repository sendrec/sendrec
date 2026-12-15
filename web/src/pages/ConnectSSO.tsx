import { useEffect, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { apiFetch, setAccessToken } from "../api/client";
import { AuthForm } from "../components/AuthForm";
import { Wordmark } from "../components/Wordmark";

interface PendingLink {
  email: string;
  workspace: string;
}

// Shown once, when someone with an existing account first signs in through a
// workspace's identity provider.
export function ConnectSSO() {
  const navigate = useNavigate();
  const [pending, setPending] = useState<PendingLink | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    apiFetch<PendingLink>("/api/auth/sso/link")
      .then((data) => data && setPending(data))
      .catch((err) => setError(err instanceof Error ? err.message : "Something went wrong"));
  }, []);

  if (error) {
    return (
      <main className="auth-container">
        <div className="auth-brand">
          <Wordmark variant="auth" />
        </div>
        <div className="auth-card auth-centered">
          <h1>Connect single sign-on</h1>
          <div className="auth-error-banner">{error}</div>
          <Link to="/login">Back to sign in</Link>
        </div>
      </main>
    );
  }

  if (!pending) return null;

  async function handleConnect({ password }: { password: string }) {
    const result = await apiFetch<{ accessToken: string }>("/api/auth/sso/link", {
      method: "POST",
      body: JSON.stringify({ password }),
    });
    if (result) {
      setAccessToken(result.accessToken);
      navigate("/");
    }
  }

  return (
    <AuthForm
      title="Is this your account?"
      submitLabel="Connect and sign in"
      onSubmit={handleConnect}
      initialEmail={pending.email}
      emailReadOnly
      notice={`Enter your SendRec password to connect single sign-on for ${pending.workspace}. From then on, whoever manages sign-in for that workspace can access this account. You only do this once.`}
      footer={
        <>
          No password yet? <Link to="/forgot-password">Set one</Link>, then sign in with SSO again.
          <Link to="/login" className="auth-footer-link-block">
            Cancel
          </Link>
        </>
      }
    />
  );
}
