import { useEffect, useRef, useState } from "react";
import { useLocation } from "react-router";
import { ChevronRight, ExternalLink } from "lucide-react";

import { type Schemas } from "@/api/client";
import {
  CATEGORY_MODES,
  licenseNoticesFromError,
  needsAcknowledgement,
  useFilterCategories,
  useUpdateFilterCategory,
  type CategoryMode,
  type LicenseNotice,
} from "@/api/filterCategories";
import { useCan } from "@/auth/AuthProvider";
import { ErrorAlert, formatAgo, StatusDot } from "@/components/common";
import { LicenseNoticeDialog } from "@/components/categories";
import { HelpTip } from "@/components/HelpTip";
import { PageHeader } from "@/components/layout/AppShell";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { cn } from "@/lib/utils";

type Category = Schemas["FilterCategory"];
type Source = Schemas["FilterCategorySource"];
type Update = Schemas["FilterCategoryUpdate"];

type Pending = { key: string; body: Update; notices: LicenseNotice[] };

const EXPANDED_KEY = "nexora-categories-expanded";

// The stored expanded set is a convenience: unreadable, corrupt or non-array values start collapsed.
function readExpanded(): Set<string> {
  try {
    const v: unknown = JSON.parse(localStorage.getItem(EXPANDED_KEY) ?? "[]");
    return new Set(
      Array.isArray(v)
        ? v.filter((k): k is string => typeof k === "string")
        : [],
    );
  } catch {
    return new Set();
  }
}

function writeExpanded(keys: Set<string>) {
  try {
    localStorage.setItem(EXPANDED_KEY, JSON.stringify([...keys]));
  } catch {
    // Storage unavailable (private mode, quota): the state lasts for this visit only.
  }
}

function matches(c: Category, query: string): boolean {
  const q = query.trim().toLowerCase();
  const hit = (v: string) => v.toLowerCase().includes(q);
  return (
    hit(c.name) ||
    hit(c.key) ||
    c.sources.some((s) => hit(s.name) || hit(s.key))
  );
}

export function FilterCategoriesPage() {
  const canUpdate = useCan("updateFilterCategory");
  const categories = useFilterCategories();
  const update = useUpdateFilterCategory();
  const [pending, setPending] = useState<Pending | null>(null);
  const [expanded, setExpanded] = useState(readExpanded);
  const [query, setQuery] = useState("");
  // Categories the operator collapsed while a search forces its matches open; reset per query.
  const [searchClosed, setSearchClosed] = useState<Set<string>>(
    () => new Set(),
  );
  const { hash } = useLocation();
  const linked = hash.startsWith("#category-")
    ? hash.slice("#category-".length)
    : "";
  const loaded = categories.data !== undefined;

  useEffect(() => writeExpanded(expanded), [expanded]);

  // A #category-<key> link expands its category, on arrival and on in-app hash changes.
  const [seenLink, setSeenLink] = useState("");
  if (linked !== seenLink) {
    setSeenLink(linked);
    if (linked !== "" && !expanded.has(linked)) {
      setExpanded(new Set(expanded).add(linked));
    }
  }

  useEffect(() => {
    if (linked !== "" && loaded) {
      document.getElementById(`category-${linked}`)?.scrollIntoView();
    }
  }, [linked, loaded]);

  const searching = query.trim() !== "";
  const visible = (categories.data ?? []).filter(
    (c) => !searching || matches(c, query),
  );
  const isOpen = (key: string) =>
    searching ? !searchClosed.has(key) : expanded.has(key);

  function toggle(key: string) {
    const flip = (prev: Set<string>) => {
      const next = new Set(prev);
      if (!next.delete(key)) next.add(key);
      return next;
    };
    if (searching) setSearchClosed(flip);
    else setExpanded(flip);
  }

  function setAll(open: boolean) {
    const keys = (categories.data ?? []).map((c) => c.key);
    setExpanded(new Set(open ? keys : []));
    setSearchClosed(new Set(open ? [] : keys));
  }

  function send(key: string, body: Update) {
    update.mutate(
      { key, body },
      {
        onError: (err) => {
          // The server has the final word (the catalog may have changed since the page loaded): its refusal
          // opens the same notice instead of an error.
          const notices = licenseNoticesFromError(err, categories.data);
          if (notices && !body.acknowledge_license) {
            setPending({ key, body, notices });
          }
        },
      },
    );
  }

  function apply(category: Category, body: Update) {
    update.reset();
    const notices = needsAcknowledgement(category, body);
    if (notices.length > 0) {
      setPending({ key: category.key, body, notices });
      return;
    }
    send(category.key, body);
  }

  return (
    <>
      <PageHeader
        title="Filter categories"
        description="Curated block lists by category. Sources, licenses and attribution ship with Nexora and cannot be edited; set each category to Off, Groups only or Everyone, and turn individual sources on or off."
      />
      <ErrorAlert
        error={categories.error}
        prefix="Could not load categories"
        className="mb-4"
      />
      {pending === null && (
        <ErrorAlert
          error={update.error}
          prefix="Could not update the category"
          thing="This category"
          className="mb-4"
        />
      )}
      {!canUpdate && categories.data && (
        <p className="text-muted-foreground mb-4 text-sm">
          Operators and administrators can enable categories and sources.
        </p>
      )}
      {categories.isPending && (
        <p className="text-muted-foreground text-sm">Loading…</p>
      )}
      {categories.data && (
        <div className="mb-4 flex flex-wrap items-center gap-2">
          <div className="flex w-full items-center gap-1.5 sm:w-auto">
            <Input
              data-testid="categories-search"
              data-help="categories-search"
              type="search"
              aria-label="Search categories and sources"
              placeholder="Search categories and sources"
              value={query}
              onChange={(e) => {
                setQuery(e.target.value);
                setSearchClosed(new Set());
              }}
              className="min-w-0 flex-1 sm:w-72 sm:flex-none"
            />
            <HelpTip id="categories-search" label="Search" />
          </div>
          <Button
            data-testid="categories-expand-all"
            variant="outline"
            size="sm"
            onClick={() => setAll(true)}
          >
            Expand all
          </Button>
          <Button
            data-testid="categories-collapse-all"
            variant="outline"
            size="sm"
            onClick={() => setAll(false)}
          >
            Collapse all
          </Button>
        </div>
      )}
      {categories.data && visible.length === 0 && (
        <p className="text-muted-foreground text-sm">
          No category or source matches “{query.trim()}”.
        </p>
      )}
      <div className="grid gap-3">
        {visible.map((c) => (
          <CategoryCard
            key={c.key}
            category={c}
            open={isOpen(c.key)}
            onToggleOpen={() => toggle(c.key)}
            disabled={!canUpdate || update.isPending || pending !== null}
            onChange={(body) => apply(c, body)}
          />
        ))}
      </div>
      <LicenseNoticeDialog
        notices={pending?.notices ?? null}
        confirmLabel="Acknowledge and enable"
        pending={update.isPending}
        onCancel={() => {
          update.reset();
          setPending(null);
        }}
        onConfirm={() => {
          if (pending) {
            send(pending.key, { ...pending.body, acknowledge_license: true });
          }
          setPending(null);
        }}
      />
    </>
  );
}

function CategoryCard({
  category: c,
  open,
  onToggleOpen,
  disabled,
  onChange,
}: {
  category: Category;
  open: boolean;
  onToggleOpen: () => void;
  disabled: boolean;
  onChange: (body: Update) => void;
}) {
  const enabledSources = c.sources.filter((s) => s.enabled);
  const entries = enabledSources.reduce((n, s) => n + s.entry_count, 0);
  const failed = enabledSources.some((s) => s.last_error);
  const nonCommercial = c.sources.some((s) => s.commercial_use === false);
  const headingId = `category-heading-${c.key}`;
  const sourcesId = `category-sources-${c.key}`;
  return (
    <Card
      id={`category-${c.key}`}
      data-testid={`category-${c.key}`}
      aria-labelledby={headingId}
      role="region"
      className="scroll-mt-4 overflow-hidden"
    >
      <div className="flex flex-wrap items-center gap-2 px-4 py-3">
        {/* Accordion pattern: the heading wraps the disclosure button, the mode control stays outside it. */}
        <h2 className="min-w-0 flex-1 basis-64">
          <button
            type="button"
            data-testid={`category-toggle-${c.key}`}
            aria-expanded={open}
            aria-controls={sourcesId}
            onClick={onToggleOpen}
            className="focus-visible:ring-ring flex w-full items-start gap-2 rounded-md text-left focus-visible:ring-1 focus-visible:outline-none"
          >
            <ChevronRight
              aria-hidden
              className={cn(
                "text-muted-foreground mt-0.5 h-4 w-4 shrink-0 transition-transform",
                open && "rotate-90",
              )}
            />
            <span className="min-w-0">
              <span id={headingId} className="block font-semibold">
                {c.name}
              </span>
              <span className="text-muted-foreground block text-sm font-normal">
                {c.description}
              </span>
            </span>
          </button>
        </h2>
        <span
          data-testid={`category-summary-${c.key}`}
          className="text-muted-foreground text-xs whitespace-nowrap tabular-nums"
        >
          {enabledSources.length} of {c.sources.length} sources on
          {entries > 0 && ` · ${entries.toLocaleString()} entries`}
        </span>
        {failed ? (
          <span data-testid={`category-stale-${c.key}`}>
            <StatusDot tone="destructive">Failed</StatusDot>
          </span>
        ) : (
          c.stale && (
            <span data-testid={`category-stale-${c.key}`}>
              <StatusDot tone="warning">Stale</StatusDot>
            </span>
          )
        )}
        {nonCommercial && (
          <Badge
            variant="outline"
            data-testid={`category-noncommercial-${c.key}`}
            title="A source in this category is not free for commercial use"
            className="border-warning/50 text-warning whitespace-nowrap"
          >
            Non-commercial
          </Badge>
        )}
        <HelpTip id="category-mode" label="Category mode" />
        <ModeControl
          category={c}
          disabled={disabled}
          onChange={(mode) =>
            onChange({
              mode,
              revision: c.revision,
              acknowledge_license: false,
            })
          }
        />
      </div>
      <div id={sourcesId}>
        {open && (
          <Table className="border-t">
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="pl-5">Source</TableHead>
                <TableHead>License</TableHead>
                <TableHead>Attribution</TableHead>
                <TableHead className="text-right">Entries</TableHead>
                <TableHead>Last refresh</TableHead>
                <TableHead className="w-24 pr-5">
                  <span className="inline-flex items-center gap-1.5">
                    Enabled
                    <HelpTip id="source-toggle" label="Source switch" />
                  </span>
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {c.sources.map((s) => (
                <SourceRow
                  key={s.key}
                  source={s}
                  disabled={disabled}
                  onToggle={(v) =>
                    onChange({
                      mode: c.mode,
                      revision: c.revision,
                      acknowledge_license: false,
                      sources: [{ key: s.key, enabled: v }],
                    })
                  }
                />
              ))}
            </TableBody>
          </Table>
        )}
      </div>
    </Card>
  );
}

/**
 * Off / Groups only / Everyone as a radio group: arrow keys move the choice, Tab enters and leaves
 * the group once. It sits in the collapsed row, so a category can be changed without opening it.
 */
function ModeControl({
  category: c,
  disabled,
  onChange,
}: {
  category: Category;
  disabled: boolean;
  onChange: (mode: CategoryMode) => void;
}) {
  const refs = useRef<(HTMLButtonElement | null)[]>([]);
  function move(from: number, step: number) {
    const next = (from + step + CATEGORY_MODES.length) % CATEGORY_MODES.length;
    refs.current[next]?.focus();
    onChange(CATEGORY_MODES[next].mode);
  }
  return (
    <div
      role="radiogroup"
      aria-label={`Mode of ${c.name}`}
      data-testid={`category-mode-${c.key}`}
      data-help="category-mode"
      className="bg-muted inline-flex rounded-md p-0.5"
    >
      {CATEGORY_MODES.map(({ mode, label }, i) => {
        const checked = c.mode === mode;
        return (
          <button
            key={mode}
            ref={(el) => {
              refs.current[i] = el;
            }}
            type="button"
            role="radio"
            aria-checked={checked}
            aria-label={`${label} for ${c.name}`}
            data-testid={`category-mode-${c.key}-${mode}`}
            tabIndex={checked ? 0 : -1}
            disabled={disabled}
            onClick={() => !checked && onChange(mode)}
            onKeyDown={(e) => {
              if (e.key === "ArrowRight" || e.key === "ArrowDown") {
                e.preventDefault();
                move(i, 1);
              } else if (e.key === "ArrowLeft" || e.key === "ArrowUp") {
                e.preventDefault();
                move(i, -1);
              }
            }}
            className={cn(
              "focus-visible:ring-ring rounded px-2.5 py-1 text-xs font-medium whitespace-nowrap focus-visible:ring-2 focus-visible:outline-none disabled:cursor-not-allowed disabled:opacity-50",
              checked
                ? "bg-background text-foreground shadow-sm"
                : "text-muted-foreground hover:text-foreground",
            )}
          >
            {label}
          </button>
        );
      })}
    </div>
  );
}

function SourceRow({
  source: s,
  disabled,
  onToggle,
}: {
  source: Source;
  disabled: boolean;
  onToggle: (enabled: boolean) => void;
}) {
  return (
    <TableRow data-testid={`source-row-${s.key}`}>
      <TableCell className="py-3 pl-5 align-top">
        <div className="font-medium">{s.name}</div>
        <a
          href={s.url}
          target="_blank"
          rel="noreferrer"
          className="text-muted-foreground hover:text-foreground inline-flex max-w-xs items-center gap-1 font-mono text-xs break-all underline-offset-2 hover:underline"
        >
          {s.url}
          <ExternalLink aria-hidden className="h-3 w-3 shrink-0" />
        </a>
        {s.archive_member && (
          <div className="text-muted-foreground font-mono text-xs break-all">
            member {s.archive_member}
          </div>
        )}
      </TableCell>
      <TableCell className="py-3 align-top">
        <a
          href={s.license_url}
          target="_blank"
          rel="noreferrer"
          className="whitespace-nowrap underline underline-offset-2"
        >
          {s.license}
        </a>
        {!s.commercial_use && (
          <div className="mt-1">
            <Badge
              variant="outline"
              data-testid={`source-noncommercial-${s.key}`}
              title={s.notice}
              className="border-warning/50 text-warning whitespace-nowrap"
            >
              Not free for commercial use
            </Badge>
          </div>
        )}
      </TableCell>
      <TableCell className="py-3 align-top text-sm">{s.attribution}</TableCell>
      <TableCell className="py-3 text-right align-top tabular-nums">
        {s.entry_count.toLocaleString()}
      </TableCell>
      <TableCell className="py-3 align-top">
        <div className="text-sm whitespace-nowrap">
          {formatAgo(s.last_success_at)}
        </div>
        {s.last_error ? (
          <div className="mt-0.5 max-w-xs">
            <StatusDot tone="destructive">Failed</StatusDot>
            <div className="text-destructive text-xs break-words">
              {s.last_error}
            </div>
          </div>
        ) : (
          s.stale && <StatusDot tone="warning">Stale</StatusDot>
        )}
      </TableCell>
      <TableCell className="py-3 pr-5 align-top">
        <Switch
          data-testid={`source-toggle-${s.key}`}
          data-help="source-toggle"
          aria-label={`Enable source ${s.name}`}
          checked={s.enabled}
          disabled={disabled}
          onCheckedChange={onToggle}
        />
      </TableCell>
    </TableRow>
  );
}
