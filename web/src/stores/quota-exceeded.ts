import { create } from "zustand";
import type { QuotaExceededContext } from "@/lib/workspace-quota";

interface QuotaExceededState {
  open: boolean;
  context: QuotaExceededContext | null;
  rawContext: unknown;
  message: string | null;
  show: (payload: { context?: QuotaExceededContext | null; rawContext?: unknown; message?: string | null }) => void;
  close: () => void;
}

export const useQuotaExceededStore = create<QuotaExceededState>((set) => ({
  open: false,
  context: null,
  rawContext: null,
  message: null,
  show: ({ context = null, rawContext = null, message = null }) =>
    set({ open: true, context, rawContext, message }),
  close: () => set({ open: false, context: null, rawContext: null, message: null }),
}));
