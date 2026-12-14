import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import "./styles/tokens.css";
import { App } from "./App";
import { registerServiceWorker } from "./lib/push";

const rootEl = document.getElementById("root");
if (!rootEl) throw new Error("index.html has no #root element");

createRoot(rootEl).render(
  <StrictMode>
    <App />
  </StrictMode>,
);

// The service worker shows Web Push notifications; it caches nothing.
registerServiceWorker().catch((err: unknown) => console.warn("service worker:", err));
