import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import App, { opening } from "./App";
import { applySavedTheme } from "./lib/theme";
import { readEarly } from "./lib/search";
import "./styles.css";
import "./dashboard.css";

applySavedTheme();
// Start the opening tab's reads alongside React's first render.
const earlyPaths = {
  explorer: ["/demo/corpora", "/v0/search/profiles"],
  feed: ["/demo/corpora", "/demo/feed", "/demo/alerts", "/v0/connectors"],
  alerts: ["/demo/alerts"],
  sources: ["/v0/connectors"],
  admin: ["/v0/connectors"],
};
readEarly(["/demo/session", ...earlyPaths[opening]]);

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
