import { create } from "zustand";
import { miscT } from "@/lib/misc-t";
import { api } from "@/lib/api";
import { apiErrorMessage } from "@/lib/api-error";
import type {
  CreateProjectRequest,
  CreateStatusRequest,
  PaginatedResponse,
  Project,
  TaskStatus,
} from "@/types";

function getErrorMessage(error: unknown): string {
  return apiErrorMessage(error, miscT("errors.requestFailed", "Request failed"));
}

function replaceProject(
  state: { projects: Project[]; currentProject: Project | null },
  id: string,
  updated: Project,
) {
  return {
    projects: state.projects.map((p) => (p.id === id ? updated : p)),
    currentProject:
      state.currentProject?.id === id ? updated : state.currentProject,
  };
}

interface ProjectState {
  projects: Project[];
  currentProject: Project | null;
  statuses: TaskStatus[];
  isLoading: boolean;
  /** A project list has been answered (possibly empty, possibly with an error): "not found" is final. */
  loaded: boolean;
  /** The workspace the answered list belongs to: a list left from another workspace says nothing about this one. */
  loadedWorkspaceId: string | null;
  error: string | null;

  fetchProjects: (workspaceId: string) => Promise<void>;
  setCurrentProject: (project: Project) => void;
  setCurrentProjectBySlug: (slug: string) => boolean;
  createProject: (
    workspaceId: string,
    req: CreateProjectRequest,
  ) => Promise<Project>;
  updateProject: (
    id: string,
    req: Partial<CreateProjectRequest>,
  ) => Promise<void>;
  deleteProject: (id: string) => Promise<void>;
  archiveProject: (id: string) => Promise<void>;
  unarchiveProject: (id: string) => Promise<void>;

  fetchStatuses: (projectId: string) => Promise<void>;
  createStatus: (
    projectId: string,
    req: CreateStatusRequest,
  ) => Promise<TaskStatus>;
  updateStatus: (
    projectId: string,
    statusId: string,
    req: Partial<CreateStatusRequest>,
  ) => Promise<void>;
  deleteStatus: (projectId: string, statusId: string) => Promise<void>;
  reorderStatuses: (projectId: string, statusIds: string[]) => Promise<void>;
}

// A late status response must not replace the columns of a newer project.
let latestFetchStatuses = 0;

export const useProjectStore = create<ProjectState>((set, get) => ({
  projects: [],
  currentProject: null,
  statuses: [],
  isLoading: false,
  loaded: false,
  loadedWorkspaceId: null,
  error: null,

  fetchProjects: async (workspaceId: string) => {
    set({ isLoading: true, error: null });
    try {
      const page = await api<PaginatedResponse<Project>>(
        `/api/v1/workspaces/${workspaceId}/projects`,
      );
      set({ projects: page.items ?? [], isLoading: false, loaded: true, loadedWorkspaceId: workspaceId, error: null });
    } catch (error) {
      set({
        projects: [],
        currentProject: null,
        isLoading: false,
        loaded: true,
        loadedWorkspaceId: workspaceId,
        error: getErrorMessage(error),
      });
    }
  },

  setCurrentProject: (project: Project) => {
    set({ currentProject: project });
  },

  setCurrentProjectBySlug: (slug: string): boolean => {
    const proj = get().projects.find((p) => p.slug === slug);
    if (proj) {
      set({ currentProject: proj });
      return true;
    }
    return false;
  },

  createProject: async (
    workspaceId: string,
    req: CreateProjectRequest,
  ): Promise<Project> => {
    const project = await api<Project>(
      `/api/v1/workspaces/${workspaceId}/projects`,
      { method: "POST", body: req },
    );
    set((state) => ({ projects: [...state.projects, project] }));
    return project;
  },

  updateProject: async (
    id: string,
    req: Partial<CreateProjectRequest>,
  ) => {
    const updated = await api<Project>(`/api/v1/projects/${id}`, {
      method: "PATCH",
      body: req,
    });
    set((state) => ({
      projects: state.projects.map((p) => (p.id === id ? updated : p)),
      currentProject:
        state.currentProject?.id === id ? updated : state.currentProject,
    }));
  },

  deleteProject: async (id: string) => {
    await api(`/api/v1/projects/${id}`, { method: "DELETE" });
    set((state) => ({
      projects: state.projects.filter((p) => p.id !== id),
      currentProject:
        state.currentProject?.id === id ? null : state.currentProject,
    }));
  },

  // Archive state has its own routes — PATCH refuses is_archived.
  // The project stays in `projects` (lookups by id must still resolve its
  // name); the sidebar is what splits live from archived.
  archiveProject: async (id: string) => {
    const updated = await api<Project>(`/api/v1/projects/${id}/archive`, {
      method: "POST",
    });
    set((state) => replaceProject(state, id, updated));
  },

  unarchiveProject: async (id: string) => {
    const updated = await api<Project>(`/api/v1/projects/${id}/unarchive`, {
      method: "POST",
    });
    set((state) => replaceProject(state, id, updated));
  },

  fetchStatuses: async (projectId: string) => {
    const requestId = ++latestFetchStatuses;
    set({ error: null });
    try {
      const statuses = await api<TaskStatus[]>(
        `/api/v1/projects/${projectId}/statuses`,
      );
      if (requestId !== latestFetchStatuses) return;
      set({ statuses: statuses ?? [], error: null });
    } catch (error) {
      if (requestId !== latestFetchStatuses) return;
      set({ statuses: [], error: getErrorMessage(error) });
    }
  },

  createStatus: async (
    projectId: string,
    req: CreateStatusRequest,
  ): Promise<TaskStatus> => {
    const status = await api<TaskStatus>(
      `/api/v1/projects/${projectId}/statuses`,
      { method: "POST", body: req },
    );
    set((state) => ({
      statuses: [
        ...state.statuses.map((s) =>
          status.is_default && s.project_id === status.project_id
            ? { ...s, is_default: false }
            : s,
        ),
        status,
      ],
    }));
    return status;
  },

  updateStatus: async (
    projectId: string,
    statusId: string,
    req: Partial<CreateStatusRequest>,
  ) => {
    const updated = await api<TaskStatus>(
      `/api/v1/projects/${projectId}/statuses/${statusId}`,
      { method: "PATCH", body: req },
    );
    set((state) => ({
      statuses: state.statuses.map((s) =>
        s.id === statusId
          ? updated
          : updated.is_default && s.project_id === updated.project_id
            ? { ...s, is_default: false }
            : s,
      ),
    }));
  },

  deleteStatus: async (projectId: string, statusId: string) => {
    await api(`/api/v1/projects/${projectId}/statuses/${statusId}`, {
      method: "DELETE",
    });
    set((state) => ({
      statuses: state.statuses.filter((s) => s.id !== statusId),
    }));
  },

  reorderStatuses: async (projectId: string, statusIds: string[]) => {
    await api(
      `/api/v1/projects/${projectId}/statuses/reorder`,
      { method: "PUT", body: { status_ids: statusIds } },
    );
    // Backend returns {"status":"ok"}, re-fetch to get ordered list
    await get().fetchStatuses(projectId);
  },
}));
