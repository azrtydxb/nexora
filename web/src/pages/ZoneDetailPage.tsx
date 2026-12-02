import { useState } from "react";
import { ChevronLeft, Trash2 } from "lucide-react";
import { Link, useNavigate, useParams } from "react-router";

import { useZone } from "@/api/zones";
import { useCan } from "@/auth/AuthProvider";
import { ErrorAlert } from "@/components/common";
import { PageHeader } from "@/components/layout/AppShell";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { ZoneZonemdCard } from "@/pages/ZoneZonemdCard";
import { ZoneDnssecTab } from "@/pages/ZoneDnssecTab";
import { ZoneImportExportTab } from "@/pages/ZoneImportExportTab";
import { ZoneRecordsTab } from "@/pages/ZoneRecordsTab";
import { ZoneTransfersTab } from "@/pages/ZoneTransfersTab";
import { DeleteZoneDialog } from "@/pages/ZoneViewDialogs";
import { ZoneViewsTab } from "@/pages/ZoneViewsTab";

export function ZoneDetailPage() {
  const { zoneId = "" } = useParams();
  const navigate = useNavigate();
  const zone = useZone(zoneId);
  const canDelete = useCan("deleteZone");
  const [deleting, setDeleting] = useState(false);
  const z = zone.data;
  // A named view is a concrete zone of a family; views are managed from the default zone.
  const isView = !!z?.view_of;

  return (
    <>
      <Link
        to="/zones"
        className="text-muted-foreground hover:text-foreground mb-2 inline-flex items-center gap-1 text-sm"
      >
        <ChevronLeft className="h-4 w-4" />
        Zones
      </Link>
      <ErrorAlert
        error={zone.error}
        prefix="Could not load the zone"
        className="mb-4"
      />
      {zone.isPending && (
        <Card className="text-muted-foreground p-5 text-sm">Loading…</Card>
      )}
      {z && (
        <>
          <PageHeader
            title={z.name}
            actions={
              canDelete &&
              !isView && (
                <Button
                  variant="outline"
                  className="hover:text-destructive"
                  onClick={() => setDeleting(true)}
                >
                  <Trash2 className="mr-1.5 h-4 w-4" />
                  Delete zone
                </Button>
              )
            }
          />
          <div className="text-muted-foreground -mt-4 mb-6 flex flex-wrap items-center gap-2 text-sm">
            <Badge variant="secondary">
              {z.kind === "primary" ? "Primary" : "Secondary"}
            </Badge>
            <span className="tabular-nums">serial {z.serial}</span>
            <span aria-hidden>·</span>
            <span className="tabular-nums">default TTL {z.default_ttl}</span>
            {isView && (
              <>
                <Badge variant="outline" data-testid="zone-view-badge">
                  view {z.view_name}
                </Badge>
                <Badge variant="outline">{z.state}</Badge>
                <span className="font-mono text-xs">
                  {z.match_cidrs.join(", ")}
                </span>
                <Link
                  to={`/zones/${z.view_of}`}
                  className="text-primary hover:underline"
                >
                  Default view and all views
                </Link>
              </>
            )}
            {!isView && z.view_count > 0 && (
              <Badge variant="outline" data-testid="zone-view-count">
                {z.view_count} named view{z.view_count === 1 ? "" : "s"}
              </Badge>
            )}
            {z.dnssec_enabled && (
              <Badge variant="outline" className="border-success/40">
                signed
              </Badge>
            )}
          </div>
          <ZoneZonemdCard key={z.id} zone={z} />
          <Tabs defaultValue="records">
            <div className="max-w-full overflow-x-auto">
              <TabsList>
                <TabsTrigger value="records">Records</TabsTrigger>
                {!isView && <TabsTrigger value="views">Views</TabsTrigger>}
                <TabsTrigger value="transfers">Transfers</TabsTrigger>
                <TabsTrigger value="dnssec">DNSSEC</TabsTrigger>
                <TabsTrigger value="import-export">Import/Export</TabsTrigger>
              </TabsList>
            </div>
            <TabsContent value="records" className="mt-4">
              <ZoneRecordsTab zone={z} />
            </TabsContent>
            {!isView && (
              <TabsContent value="views" className="mt-4">
                <ZoneViewsTab zone={z} />
              </TabsContent>
            )}
            <TabsContent value="transfers" className="mt-4">
              <ZoneTransfersTab zone={z} />
            </TabsContent>
            <TabsContent value="dnssec" className="mt-4">
              <ZoneDnssecTab zone={z} />
            </TabsContent>
            <TabsContent value="import-export" className="mt-4">
              <ZoneImportExportTab zone={z} />
            </TabsContent>
          </Tabs>
          {deleting && (
            <DeleteZoneDialog
              zone={z}
              onDeleted={() => void navigate("/zones")}
              onClose={() => setDeleting(false)}
            />
          )}
        </>
      )}
    </>
  );
}
