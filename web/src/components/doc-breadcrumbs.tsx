import { ChevronRight } from "lucide-react";
import { useTranslation } from "react-i18next";
import { buildDocPath } from "@/components/doc-tree";
import { cn } from "@/lib/cn";
import type { ProjectDocument } from "@/types";

export interface DocBreadcrumbsProps {
  /** The project's documents — the same flat list the tree is built from. */
  documents: ProjectDocument[];
  /**
   * The open document. Supplies the last crumb, and stands in for the whole
   * trail when the list has not loaded yet (a deep link straight to /docs/:id
   * renders the document before the tree exists).
   */
  current: ProjectDocument;
  /** Label of the leading crumb, the one that goes back to the docs root. */
  rootLabel?: string;
  onNavigateRoot: () => void;
  onNavigate: (doc: ProjectDocument) => void;
  className?: string;
}

/**
 * Where this page sits: root / ancestor / ancestor / this page.
 *
 * Everything but the last crumb navigates. The last one is the page you are on,
 * so it is text with aria-current rather than a link to here.
 */
export function DocBreadcrumbs({
  documents,
  current,
  rootLabel,
  onNavigateRoot,
  onNavigate,
  className,
}: DocBreadcrumbsProps) {
  const { t } = useTranslation("docs");
  const path = buildDocPath(documents, current.id);
  // The leaf's title comes from `current`, not from the list: after a rename
  // the open document is updated first, and reading the stale copy would show
  // the old title in the crumb next to the new one in the heading.
  const ancestors = path.length > 0 ? path.slice(0, -1) : [];

  const hasCollapsedAncestors = ancestors.length >= 2;
  const lastAncestorIndex = ancestors.length - 1;

  return (
    <nav aria-label={t("breadcrumbs.label")} className={cn("min-w-0", className)}>
      <ol className="flex flex-nowrap items-center gap-x-1 overflow-hidden text-xs text-muted-foreground md:flex-wrap md:gap-y-0.5 md:overflow-visible">
        <li className="flex shrink-0 items-center gap-x-1">
          <button
            type="button"
            onClick={onNavigateRoot}
            className="rounded-sm hover:text-foreground hover:underline"
          >
            {rootLabel ?? t("tree.heading")}
          </button>
          <ChevronRight
            aria-hidden="true"
            className={cn(
              "h-3 w-3 shrink-0 opacity-60",
              ancestors.length === 0 && "hidden md:inline-block",
            )}
          />
        </li>

        {hasCollapsedAncestors && (
          <li
            aria-hidden="true"
            data-testid="doc-breadcrumbs-ellipsis"
            className="flex shrink-0 items-center gap-x-1 md:hidden"
          >
            <span>…</span>
            <ChevronRight className="h-3 w-3 shrink-0 opacity-60" />
          </li>
        )}

        {ancestors.map((ancestor, index) => {
          const isImmediateParent = index === lastAncestorIndex;
          return (
            <li
              key={ancestor.id}
              className={cn(
                "min-w-0 items-center gap-x-1",
                isImmediateParent ? "flex" : "hidden md:flex",
              )}
            >
              <button
                type="button"
                onClick={() => onNavigate(ancestor)}
                className="min-w-0 max-w-full truncate rounded-sm text-left hover:text-foreground hover:underline md:max-w-[14rem]"
              >
                {ancestor.title}
              </button>
              <ChevronRight
                aria-hidden="true"
                className={cn(
                  "h-3 w-3 shrink-0 opacity-60",
                  isImmediateParent && "hidden md:inline-block",
                )}
              />
            </li>
          );
        })}

        <li className="hidden min-w-0 md:block">
          <span
            aria-current="page"
            className="block max-w-[22rem] truncate font-medium text-foreground"
          >
            {current.title}
          </span>
        </li>
      </ol>
    </nav>
  );
}
