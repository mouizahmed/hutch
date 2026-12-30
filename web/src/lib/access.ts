import type { ConfigSetting } from "./api.ts";
import { count } from "./states.ts";

/** What to say after Sign out all: "" when no device gets notifications. */
export function stillNotified(devices: number): string {
  if (devices === 0) return "";
  return `${count(devices, "device")} still ${devices === 1 ? "gets" : "get"} notifications: signing out doesn't stop them.`;
}

/** The logins and tags api.tailscale_allow lets in, from GET /v1/config/explain. */
export function tailscaleAllowed(settings: ConfigSetting[]): string[] {
  const value = settings.find((s) => s.key === "api.tailscale_allow")?.value;
  return Array.isArray(value) ? value.map(String) : [];
}
