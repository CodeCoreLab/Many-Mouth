import { createContext, useContext } from "react";
import { DEFAULT_PROVIDER, type ProviderId } from "./providers";

export type ProviderFilterValue = ProviderId;

type ProviderContextValue = {
  provider: ProviderFilterValue;
  setProvider: (value: ProviderFilterValue) => void;
};

const ProviderContext = createContext<ProviderContextValue>({
  provider: DEFAULT_PROVIDER,
  setProvider: () => {},
});

export const ProviderFilterProvider = ProviderContext.Provider;

export function useProviderFilter(): ProviderContextValue {
  return useContext(ProviderContext);
}
