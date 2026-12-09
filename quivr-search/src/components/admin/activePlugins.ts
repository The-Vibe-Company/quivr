// The active plan's plugins, read by the always-on Bottlenecks section and by
// the Plugins tab. Its own module so the Plugins tab can load only when opened.
import { useCallback, useEffect, useState } from "react";
import type { StatsStatus } from "../../lib/adminStats";
import { APIError, request } from "../../lib/search";
import type { ActivePlugin } from "../../lib/health";

const PLUGINS_MS = 30000;

/** The active plan's plugins through the facade, reread every 30 s. */
export function useActivePlugins(onUnauthorized: () => void) {
  const [items, setItems] = useState<ActivePlugin[] | null>(null);
  const [status, setStatus] = useState<StatsStatus>("loading");
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    const read = () =>
      request<{ items: ActivePlugin[] }>(
        "/demo/admin/plugins",
        undefined,
        controller.signal,
      )
        .then((data) => {
          setItems(data.items);
          setStatus("ready");
        })
        .catch((e) => {
          if (controller.signal.aborted) return;
          if (e instanceof APIError && e.status === 401)
            return onUnauthorized();
          setError(e instanceof Error ? e.message : "Liste indisponible.");
          // A failed poll keeps the list already on show; a refusal does not.
          setStatus((s) =>
            e instanceof APIError && e.status === 403
              ? "unavailable"
              : s === "ready"
                ? "ready"
                : "error",
          );
        });
    setStatus((s) => (s === "ready" ? s : "loading"));
    void read();
    const timer = setInterval(() => {
      if (!document.hidden) void read();
    }, PLUGINS_MS);
    return () => {
      controller.abort();
      clearInterval(timer);
    };
  }, [attempt, onUnauthorized]);
  const reload = useCallback(() => setAttempt((n) => n + 1), []);
  return { items, status, error, reload };
}
