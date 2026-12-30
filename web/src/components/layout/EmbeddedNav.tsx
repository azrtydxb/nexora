import { Link, NavLink } from "react-router";

import { cn } from "@/lib/utils";

export type EmbeddedTab = {
  route: string;
  label: string;
  /** The first screen of the tab. */
  path: string;
  active: boolean;
  /** The tab's screens when it has more than one. */
  children: { route: string; label: string; path: string; end?: boolean }[];
};

const tabClass = (active: boolean) =>
  cn(
    "focus-visible:ring-ring border-b-2 px-2.5 py-2 text-sm whitespace-nowrap transition-colors focus-visible:ring-2 focus-visible:outline-none",
    active
      ? "border-primary text-foreground font-medium"
      : "text-muted-foreground hover:text-foreground border-transparent",
  );

/** Tabs in place of the sidebar when Nexora is shown inside another product's interface. */
export function EmbeddedNav({ tabs }: { tabs: EmbeddedTab[] }) {
  const open = tabs.find((t) => t.active && t.children.length > 0);
  return (
    <div
      data-testid="embedded-nav"
      className="bg-background sticky top-0 z-30 border-b px-4 md:px-8"
    >
      <nav aria-label="Main" className="flex flex-wrap gap-x-1">
        {tabs.map((t) => (
          <Link
            key={t.route}
            to={t.path}
            data-testid={`nav-${t.route}`}
            aria-current={t.active ? "page" : undefined}
            className={tabClass(t.active)}
          >
            {t.label}
          </Link>
        ))}
      </nav>
      {open && (
        <nav
          aria-label={open.label}
          className="flex flex-wrap gap-x-1 border-t"
        >
          {open.children.map((c) => (
            <NavLink
              key={c.route}
              to={c.path}
              end={c.end}
              data-testid={`nav-${c.route}`}
              className={({ isActive }) => tabClass(isActive)}
            >
              {c.label}
            </NavLink>
          ))}
        </nav>
      )}
    </div>
  );
}
