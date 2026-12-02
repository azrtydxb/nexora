import { ApiError, type Schemas } from "@/api/client";
import { StructuredApiError } from "@/api/zones";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { cn } from "@/lib/utils";

type Cell = Schemas["DnssecTrustCell"];

/** Clear messages for the split-DNS error codes; the server's own text is the fallback. */
const messages: Record<string, string> = {
  duplicate_prefix:
    "One of these prefixes is already assigned to another view of this zone. A prefix can select only one view; overlapping prefixes of different lengths are fine.",
  too_many_views:
    "This zone already has the most views a zone can have (32 including the default).",
  too_many_cidrs: "A view can have at most 128 client prefixes.",
  view_name_taken: "A view with this name already exists on this zone.",
  invalid_view_name:
    'View names are 1-63 lowercase letters, digits or hyphens and cannot be "default".',
  view_needs_cidr: "A named view needs at least one client prefix.",
  view_nesting:
    "A view cannot be created under another view; use the default zone.",
  mapped_v6:
    "IPv4-mapped IPv6 prefixes are not allowed; write the prefix in IPv4 notation.",
  mapped_v6_cidr:
    "IPv4-mapped IPv6 prefixes are not allowed; write the prefix in IPv4 notation.",
  invalid_cidr: "A client prefix is not valid.",
  split_settings:
    "A split zone needs explicit transfer settings: set the transfer networks and a transfer TSIG key on the default zone and on each view (Transfers tab) before activating.",
  nameservers_needed:
    "A new primary view needs name servers, or start it as a copy of the default's records.",
  nothing_to_clone: "Only a primary default zone can be copied.",
  view_not_ready:
    "The view is not ready to be activated: a primary view needs a built image, a secondary view its first successful transfer.",
  view_state: "The view is not in the right state for this change.",
  tsig_key_bound:
    "This TSIG key is already bound to another view of this zone. A key can select only one view.",
  update_key_bound:
    "A key bound to a view for transfers cannot also be an UPDATE key of another view.",
  nat_ack_required:
    "A source address needs the NAT acknowledgement before it can select an upstream.",
  split_upstream_key_required:
    "A secondary view of a split zone needs a TSIG key for each of its primaries.",
  notify_ambiguous:
    "Another view of this zone already notifies this address with the same key.",
  upstream_ambiguous:
    "Another view of this zone already uses this upstream with the same key and source address.",
  family_has_views:
    "This zone has named views. Delete them first, or delete the zone together with its views.",
  not_a_family: "This is a named view; use its default zone for this action.",
  not_a_view: "The default zone is not a named view.",
  engine_group_not_found: "That engine group does not exist.",
  invalid_address: "That is not an IP address.",
  parent_hosted:
    "The parent zone is hosted here, so its delegation is checked per client network and is not acknowledged.",
  dnssec_external_parent_unacknowledged:
    "The parent zone is outside Nexora and has not been acknowledged. Acknowledge the external parent on the DNSSEC tab first.",
};

/** A revision conflict: the server says the object changed since it was loaded. */
export function isRevisionConflict(err: unknown): boolean {
  return (
    err instanceof ApiError && err.status === 409 && err.code === "conflict"
  );
}

/** The readable text for a failed view, binding or DNSSEC request. */
export function viewErrorText(err: unknown): string {
  if (err instanceof ApiError) {
    if (isRevisionConflict(err))
      return "This was changed by someone else. Reload to see the latest version, then repeat your change.";
    return messages[err.code] ?? err.message;
  }
  return err instanceof Error ? err.message : String(err);
}

const classTone: Record<Cell["class"], string> = {
  ok: "border-success/40 text-success",
  insecure_consistent: "border-success/40 text-success",
  unknown: "border-warning/40 text-warning",
  missing_ds: "border-destructive/50 text-destructive",
  bogus: "border-destructive/50 text-destructive",
};

/** Whether the cell class breaks validation for clients in the cell. */
export const blockingClass = (c: Cell["class"]) =>
  c === "missing_ds" || c === "bogus";

export function ClassBadge({ value }: { value: Cell["class"] }) {
  return (
    <Badge
      variant="outline"
      data-testid={`trust-class-${value}`}
      className={cn(classTone[value])}
    >
      {value.replaceAll("_", " ")}
    </Badge>
  );
}

/** The parent view x child view cells of a trust report; blocking classes are highlighted. */
export function TrustCellsTable({
  cells,
  label,
}: {
  cells: Cell[];
  label: string;
}) {
  return (
    <Table aria-label={label}>
      <TableHeader>
        <TableRow className="hover:bg-transparent">
          <TableHead>Parent view</TableHead>
          <TableHead>Child view</TableHead>
          <TableHead>Class</TableHead>
          <TableHead>Why</TableHead>
          <TableHead>Client networks</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {cells.map((c) => (
          <TableRow
            key={`${c.parent_view_id}/${c.child_view_id}`}
            data-blocking={blockingClass(c.class) ? "true" : undefined}
            className={cn(blockingClass(c.class) && "bg-destructive/10")}
          >
            <TableCell className="font-mono text-[13px]">
              {c.parent_name} · {c.parent_view}
            </TableCell>
            <TableCell className="font-mono text-[13px]">
              {c.child_name} · {c.child_view}
            </TableCell>
            <TableCell>
              <ClassBadge value={c.class} />
            </TableCell>
            <TableCell className="text-sm">{c.reason}</TableCell>
            <TableCell className="font-mono text-xs">
              {c.example_cidrs.join(", ")}
              {c.cidr_count > c.example_cidrs.length &&
                ` and ${c.cidr_count - c.example_cidrs.length} more`}
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

/**
 * The failure of a view, binding, activation, engine-group or DNSSEC request. Structured 409s show
 * their detail: capability blockers as a table, trust cells, conflicting algorithms; a stale
 * revision offers a reload.
 */
export function ViewErrorAlert({
  error,
  onReload,
  className,
}: {
  error: unknown;
  onReload?: () => void;
  className?: string;
}) {
  if (!error) return null;
  const e = error instanceof StructuredApiError ? error : null;
  return (
    <Alert
      variant="destructive"
      className={className}
      data-testid="view-error"
      data-code={error instanceof ApiError ? error.code : undefined}
    >
      <AlertDescription className="grid gap-3">
        <p>{viewErrorText(error)}</p>
        {isRevisionConflict(error) && onReload && (
          <div>
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={onReload}
            >
              Reload
            </Button>
          </div>
        )}
        {e && e.blockers.length > 0 && (
          <div className="grid gap-1.5">
            <p className="text-sm font-medium">
              These engines or management instances cannot serve split DNS yet:
            </p>
            <Table aria-label="Split DNS blockers">
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead>Kind</TableHead>
                  <TableHead>Name</TableHead>
                  <TableHead>Missing capabilities</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {e.blockers.map((b) => (
                  <TableRow key={`${b.kind}/${b.id}`}>
                    <TableCell>{b.kind}</TableCell>
                    <TableCell className="font-mono text-[13px]">
                      {b.name}
                    </TableCell>
                    <TableCell className="font-mono text-xs">
                      {(b.missing ?? []).length > 0
                        ? (b.missing ?? []).join(", ")
                        : (b.reason ?? "unknown")}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
        {e && e.cells.length > 0 && (
          <div className="grid gap-1.5">
            <p className="text-sm font-medium">
              Clients in these networks would fail DNSSEC validation:
            </p>
            <TrustCellsTable cells={e.cells} label="Blocking trust cells" />
          </div>
        )}
        {e && e.conflicts.length > 0 && (
          <div className="grid gap-1" data-testid="algorithm-conflicts">
            <p className="text-sm font-medium">
              All signed views of a zone use one algorithm
              {e.requestedAlgorithm !== undefined &&
                ` (requested ${e.requestedAlgorithm})`}
              . Already signed:
            </p>
            <ul className="list-disc pl-5 text-sm">
              {e.conflicts.map((c) => (
                <li key={c.view}>
                  {c.view} uses algorithm {c.algorithm}
                </li>
              ))}
            </ul>
          </div>
        )}
      </AlertDescription>
    </Alert>
  );
}
