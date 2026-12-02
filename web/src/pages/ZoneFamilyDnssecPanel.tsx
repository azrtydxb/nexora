import { useState } from "react";
import { TriangleAlert } from "lucide-react";

import { type Schemas } from "@/api/client";
import {
  useAcknowledgeExternalParent,
  useZoneDnssecTrust,
  useZoneFamilyDs,
} from "@/api/zones";
import { useCan } from "@/auth/AuthProvider";
import {
  ConfirmDialog,
  ErrorAlert,
  formatDateTime,
  StatusDot,
} from "@/components/common";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { TrustCellsTable } from "@/pages/ZoneViewErrors";

type Zone = Schemas["Zone"];

const statusText: Record<Schemas["DnssecTrust"]["status"], string> = {
  consistent: "Consistent: every client network sees a valid chain",
  inconsistent: "Inconsistent: some client networks fail validation",
  unknown_until_acknowledged:
    "Unknown: the parent is outside Nexora and not acknowledged",
  acknowledged: "Acknowledged by an operator",
  not_required: "Not required: no view differs in signing",
};

/** The DNSSEC state of a split family: the DS union the parent should hold, and the trust report. */
export function ZoneFamilyDnssecPanel({ zone }: { zone: Zone }) {
  const ds = useZoneFamilyDs(zone.id);
  const trust = useZoneDnssecTrust(zone.id);
  const canAck = useCan("acknowledgeZoneExternalParent");
  const ack = useAcknowledgeExternalParent(zone.id);
  const [acknowledging, setAcknowledging] = useState(false);
  const f = ds.data;
  const t = trust.data;

  return (
    <section
      aria-label="Family DNSSEC"
      className="grid min-w-0 grid-cols-[minmax(0,1fr)] gap-4"
    >
      <div>
        <h2 className="mb-1 text-sm font-semibold">
          DNSSEC across the views of {zone.name}
        </h2>
        <p className="text-muted-foreground max-w-prose text-sm">
          Each view signs with its own keys, all with one algorithm. The parent
          needs a DS record for every signed view's key. Nexora shows the set to
          publish and never changes an outside parent.
        </p>
      </div>
      <ErrorAlert error={ds.error} prefix="Could not load the DS summary" />
      {f && (
        <Card className="grid gap-4 p-5" data-testid="family-ds">
          {f.warn && (
            <Alert
              variant="destructive"
              data-testid="family-ds-warning"
              className="flex items-start gap-2"
            >
              <TriangleAlert className="mt-0.5 h-4 w-4 shrink-0" aria-hidden />
              <AlertDescription>
                {f.count} DS records at the parent; some registrars limit this
                (more than {f.threshold} is flagged).
              </AlertDescription>
            </Alert>
          )}
          {!f.warn && f.warn_transition && (
            <Alert data-testid="family-ds-transition-warning">
              <AlertDescription>
                During a key rollover the parent holds up to{" "}
                {f.count_with_retiring} DS records; some registrars limit this
                (more than {f.threshold} is flagged).
              </AlertDescription>
            </Alert>
          )}
          <dl className="grid gap-x-6 gap-y-1 text-sm md:grid-cols-[12rem_1fr]">
            <dt className="text-muted-foreground">Algorithm</dt>
            <dd>{f.algorithm === 0 ? "no view is signed" : f.algorithm}</dd>
            <dt className="text-muted-foreground">DS records wanted</dt>
            <dd data-testid="family-ds-count">
              {f.count} (limit before warning: {f.threshold}); with retiring
              keys {f.count_with_retiring}
            </dd>
          </dl>
          <div>
            <h3 className="mb-1 text-sm font-medium">
              DS set the parent should hold
            </h3>
            {f.desired.length === 0 ? (
              <p className="text-muted-foreground text-sm">
                None: no view is signed.
              </p>
            ) : (
              <pre className="bg-muted overflow-x-auto rounded-md p-3 font-mono text-xs">
                {f.desired.join("\n")}
              </pre>
            )}
          </div>
          <Table aria-label="DS per view">
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead>View</TableHead>
                <TableHead>State</TableHead>
                <TableHead>Signed</TableHead>
                <TableHead className="text-right">Pending</TableHead>
                <TableHead className="text-right">Active</TableHead>
                <TableHead className="text-right">Retiring</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {f.views.map((v) => (
                <TableRow key={v.view_id}>
                  <TableCell className="font-mono text-[13px]">
                    {v.view_name}
                  </TableCell>
                  <TableCell>{v.state}</TableCell>
                  <TableCell>{v.signed ? "yes" : "no"}</TableCell>
                  <TableCell className="text-right tabular-nums">
                    {v.pending.length}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {v.active.length}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {v.retiring.length}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </Card>
      )}
      <ErrorAlert
        error={trust.error}
        prefix="Could not load the trust report"
      />
      {t && (
        <Card className="grid gap-4 p-5" data-testid="family-trust">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="grid gap-1 text-sm">
              <span className="flex items-center gap-2">
                Parent delegation
                <Badge variant="secondary" data-testid="trust-parent-kind">
                  {t.parent.kind}
                </Badge>
                {t.parent.name && (
                  <span className="font-mono text-[13px]">{t.parent.name}</span>
                )}
              </span>
              <span data-testid="trust-status">{statusText[t.status]}</span>
              {t.parent.acknowledged && (
                <span className="text-muted-foreground">
                  Acknowledged by {t.parent.acknowledged_by ?? "an operator"}
                  {t.parent.acknowledged_at &&
                    ` on ${formatDateTime(t.parent.acknowledged_at)}`}
                </span>
              )}
            </div>
            {t.parent.kind === "external" &&
              !t.parent.acknowledged &&
              canAck && (
                <Button
                  variant="outline"
                  onClick={() => setAcknowledging(true)}
                >
                  Acknowledge external parent
                </Button>
              )}
          </div>
          {t.parent.kind === "external" && !t.parent.acknowledged && (
            <p className="text-muted-foreground text-sm">
              The parent zone is outside Nexora, so Nexora cannot check its
              delegation. Signed and unsigned views can coexist below it only
              after an operator confirms the delegation is right for every
              resolver network.
            </p>
          )}
          {t.blocking.length > 0 && (
            <Alert variant="destructive" data-testid="trust-blocking">
              <AlertDescription>
                {t.blocking.length} client network group
                {t.blocking.length === 1 ? "" : "s"} would fail validation. The
                highlighted rows below must be fixed.
              </AlertDescription>
            </Alert>
          )}
          {t.cells.length === 0 ? (
            <StatusDot tone="muted">
              No parent and child views to compare
            </StatusDot>
          ) : (
            <TrustCellsTable cells={t.cells} label="DNSSEC trust cells" />
          )}
        </Card>
      )}
      {acknowledging && (
        <ConfirmDialog
          title="Acknowledge external parent"
          description={`Confirm that the delegation of ${zone.name} at its parent, which Nexora does not host, is correct for every resolver network that reaches a view. This is recorded with your name and lets signed and unsigned views coexist below the parent.`}
          confirmLabel="Acknowledge"
          pendingLabel="Acknowledging…"
          testId="confirm-acknowledge"
          destructive={false}
          thing="This zone"
          onConfirm={() => ack.mutateAsync(zone.revision)}
          onClose={() => setAcknowledging(false)}
        />
      )}
    </section>
  );
}
