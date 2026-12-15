"use client";

import { useRouter } from "next/navigation";
import { useState } from "react";
import { ApiError, post } from "@/lib/api";

export default function LoginPage() {
  const router = useRouter();
  const [token, setToken] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      await post("/session", { token });
      setToken(""); // do not keep the secret in state or in the (kept-alive) input
      router.push("/");
    } catch (err) {
      setError(err instanceof ApiError && err.status === 401 ? "トークンが正しくありません" : err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form onSubmit={submit} className="mx-auto mt-16 max-w-sm space-y-4">
      <h1 className="text-lg font-semibold">ログイン</h1>
      <label className="block space-y-1">
        <span className="text-sm">API トークン</span>
        <input
          type="password"
          autoComplete="current-password"
          className="field"
          value={token}
          onChange={(e) => setToken(e.target.value)}
          required
        />
      </label>
      {error && <p className="text-sm text-red-600">{error}</p>}
      <button type="submit" className="btn-primary w-full" disabled={busy || !token}>
        ログイン
      </button>
    </form>
  );
}
