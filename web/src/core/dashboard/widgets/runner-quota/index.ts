import { coreCategory, coreSize } from "../../core-catalog";
import type { WidgetDescriptor } from "../../types";
import { RUNNER_QUOTA_WIDGET } from "./id";

export const catalogOnly = true;

export const descriptors: WidgetDescriptor[] = [
  {
    id: RUNNER_QUOTA_WIDGET,
    title: "Runner quota balances",
    description: "Remaining quota and next resets for Runner pools",
    category: coreCategory(RUNNER_QUOTA_WIDGET),
    origin: "core",
    scope: "user",
    actions: [],
    size: coreSize(RUNNER_QUOTA_WIDGET),
  },
];
