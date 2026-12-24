import { createContext, useContext } from "react";

/** Environment ID → slug, to show boxes' environments by name. */
export const EnvironmentNames = createContext<ReadonlyMap<string, string>>(new Map());

export function useEnvironmentName() {
  const names = useContext(EnvironmentNames);
  return (id: string) => names.get(id) ?? id;
}
