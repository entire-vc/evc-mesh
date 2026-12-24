/// <reference types="vite/client" />

interface ImportMetaEnv {
  /** "1" only in the perf-counter build (web/perf/). Never set for a shipped bundle. */
  readonly VITE_PERF_PROFILER?: string;
  /** Optional GitLab web base URL used to build MR and pipeline links for runtime refs. */
  readonly VITE_GITLAB_BASE_URL?: string;
}
