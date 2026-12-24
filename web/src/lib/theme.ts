export type Theme = "dark" | "light";

const STORAGE_KEY = "hutch.console.theme";

export function loadTheme(): Theme {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    if (saved === "light" || saved === "dark") return saved;
  } catch {
    // Ignore storage restriction.
  }
  return "dark";
}

export function applyTheme(theme: Theme) {
  document.documentElement.setAttribute("data-theme", theme);
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute("content", theme === "light" ? "#ffffff" : "#000000");
  try {
    localStorage.setItem(STORAGE_KEY, theme);
  } catch {
    // Ignore storage restriction.
  }
}
