import { createContext, useContext } from "react";
import type { Environment } from "./api";

/** Environment ID → environment, for what boxes show about theirs. */
export const Environments = createContext<ReadonlyMap<string, Environment>>(new Map());

export function useEnvironments() {
  return useContext(Environments);
}

export function useEnvironmentName() {
  const environments = useContext(Environments);
  return (id: string) => environments.get(id)?.slug ?? id;
}
