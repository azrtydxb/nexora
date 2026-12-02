import { useState, type FormEvent } from "react";
import { Link } from "react-router";
import { Plus } from "lucide-react";

import { type Schemas } from "@/api/client";
import { useEngineGroups } from "@/api/fleet";
import {
  useBindZoneTransferKey,
  usePreviewZoneView,
  useTsigKeys,
  useUnbindZoneTransferKey,
  useZone,
  useZoneTransferBindings,
  useZoneViews,
} from "@/api/zones";
import { useCan } from "@/auth/AuthProvider";
import { ErrorAlert, MessageRow, StatusDot } from "@/components/common";
import { EngineGroupSelect } from "@/components/fleet";
import { HelpTip } from "@/components/HelpTip";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  ActivateViewDialog,
  DeleteViewDialog,
  EditViewDialog,
  EngineGroupDialog,
  NewViewDialog,
} from "@/pages/ZoneViewDialogs";
import { ViewErrorAlert } from "@/pages/ZoneViewErrors";

type Zone = Schemas["Zone"];
type View = Schemas["ZoneView"];

/**
 * staged: not served yet. unavailable: active but a secondary view whose first transfer has not
 * completed, so its clients get SERVFAIL. active: served.
 */
export function viewState(v: View): "staged" | "active" | "unavailable" {
  if (v.state === "staged") return "staged";
  if (v.kind === "secondary" && !v.loaded) return "unavailable";
  return "active";
}

function StateBadge({ view }: { view: View }) {
  const s = viewState(view);
  return (
    <span
      data-testid={`view-state-${view.name}`}
      title={
        s === "unavailable"
          ? "The first transfer has not completed; clients of this view get SERVFAIL."
          : s === "staged"
            ? "Not served yet; its clients get the default view."
            : "Served to clients matching its prefixes."
      }
    >
      <StatusDot
        tone={s === "active" ? "success" : s === "staged" ? "muted" : "warning"}
      >
        {s}
      </StatusDot>
    </span>
  );
}

/** The Views tab of a default zone: the family's views, source preview, transfer keys, engine group. */
export function ZoneViewsTab({ zone }: { zone: Zone }) {
  const canCreate = useCan("createZoneView");
  const canUpdate = useCan("updateZoneView");
  const canActivate = useCan("activateZoneView");
  const canDelete = useCan("deleteZoneView");
  const views = useZoneViews(zone.id);
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<string | null>(null);
  const [activating, setActivating] = useState<string | null>(null);
  const [deleting, setDeleting] = useState<string | null>(null);
  const list = views.data ?? [];
  const byId = (id: string | null) => list.find((v) => v.id === id);
  // After a reload the dialogs read the fresh revision from the list.
  const reload = async () => (await views.refetch()).data;
  const activateView = byId(activating);
  const deleteView = byId(deleting);

  return (
    <div className="grid min-w-0 grid-cols-[minmax(0,1fr)] gap-6">
      <section aria-label="Views">
        <div className="mb-3 flex flex-wrap items-end justify-between gap-3">
          <div>
            <h2 className="mb-1 text-sm font-semibold">Views</h2>
            <p className="text-muted-foreground max-w-prose text-sm">
              A view serves its own records to the clients whose address matches
              its prefixes. The default view serves everyone else. A view never
              inherits records from another.
            </p>
          </div>
          {canCreate && (
            <Button onClick={() => setCreating(true)}>
              <Plus className="mr-1.5 h-4 w-4" />
              New view
            </Button>
          )}
        </div>
        <ErrorAlert
          error={views.error}
          prefix="Could not load the views"
          className="mb-3"
        />
        <Card className="overflow-hidden">
          <Table aria-label="Zone views">
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead>View</TableHead>
                <TableHead>Client prefixes</TableHead>
                <TableHead>State</TableHead>
                <TableHead>Kind</TableHead>
                <TableHead className="text-right">
                  <span className="inline-flex items-center gap-1.5">
                    Config revision
                    <HelpTip
                      id="view-config-revision"
                      label="Config revision"
                    />
                  </span>
                </TableHead>
                <TableHead className="text-right">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {list.map((v) => (
                <TableRow key={v.id} data-testid={`view-row-${v.name}`}>
                  <TableCell className="py-3 font-mono text-[13px]">
                    {v.is_default ? (
                      <span className="inline-flex items-center gap-2">
                        default
                        <Badge variant="secondary">Default view</Badge>
                      </span>
                    ) : (
                      <Link
                        to={`/zones/${v.id}`}
                        className="text-primary font-medium hover:underline"
                        title="Open this view's records, transfers and DNSSEC"
                      >
                        {v.name}
                      </Link>
                    )}
                  </TableCell>
                  <TableCell className="py-3 font-mono text-xs">
                    {v.is_default ? (
                      <span className="text-muted-foreground font-sans text-sm">
                        every client no named view claims
                      </span>
                    ) : (
                      v.match_cidrs.join(", ")
                    )}
                  </TableCell>
                  <TableCell className="py-3">
                    <StateBadge view={v} />
                  </TableCell>
                  <TableCell className="py-3">
                    <Badge variant="secondary">
                      {v.kind === "primary" ? "Primary" : "Secondary"}
                    </Badge>
                  </TableCell>
                  <TableCell className="py-3 text-right tabular-nums">
                    {v.config_revision}
                  </TableCell>
                  <TableCell className="py-3 text-right whitespace-nowrap">
                    {!v.is_default && (
                      <span className="inline-flex gap-1.5">
                        {canActivate && v.state === "staged" && (
                          <Button
                            size="sm"
                            variant="outline"
                            aria-label={`Activate ${v.name}`}
                            onClick={() => setActivating(v.id)}
                          >
                            Activate
                          </Button>
                        )}
                        {canUpdate && (
                          <Button
                            size="sm"
                            variant="outline"
                            aria-label={`Edit ${v.name}`}
                            onClick={() => setEditing(v.id)}
                          >
                            Edit
                          </Button>
                        )}
                        {canDelete && (
                          <Button
                            size="sm"
                            variant="outline"
                            className="hover:text-destructive"
                            aria-label={`Delete ${v.name}`}
                            onClick={() => setDeleting(v.id)}
                          >
                            Delete
                          </Button>
                        )}
                      </span>
                    )}
                  </TableCell>
                </TableRow>
              ))}
              {views.isPending && <MessageRow colSpan={6}>Loading…</MessageRow>}
              {views.isSuccess && list.length <= 1 && (
                <MessageRow colSpan={6}>
                  No named views. Every client gets the default view.
                </MessageRow>
              )}
            </TableBody>
          </Table>
        </Card>
        {!canCreate && (
          <p className="text-muted-foreground mt-2 text-sm">
            Operators and administrators can change views.
          </p>
        )}
      </section>
      <PreviewSection zone={zone} />
      <BindingsSection zone={zone} views={list} reload={reload} />
      <EngineGroupSection zone={zone} reload={reload} />
      {creating && (
        <NewViewDialog family={zone} onClose={() => setCreating(false)} />
      )}
      {editing && (
        <EditViewDialog
          key={editing}
          family={zone}
          viewId={editing}
          onClose={() => setEditing(null)}
        />
      )}
      {activateView && (
        <ActivateViewDialog
          family={zone}
          view={activateView}
          reload={reload}
          onClose={() => setActivating(null)}
        />
      )}
      {deleteView && (
        <DeleteViewDialog
          family={zone}
          view={deleteView}
          reload={reload}
          onClose={() => setDeleting(null)}
        />
      )}
    </div>
  );
}

function PreviewSection({ zone }: { zone: Zone }) {
  const preview = usePreviewZoneView(zone.id);
  const [address, setAddress] = useState("");
  const r = preview.data;

  function submit(e: FormEvent) {
    e.preventDefault();
    if (address.trim()) preview.mutate(address.trim());
  }

  return (
    <section aria-label="Source preview">
      <h2 className="mb-1 text-sm font-semibold">Source preview</h2>
      <p className="text-muted-foreground mb-3 max-w-prose text-sm">
        Shows which view serves a client address and whether that view's query
        access admits it. It reads the saved configuration and sends no DNS
        query; it does not simulate filtering or recursion. Only active views
        are selected: clients of a staged view still get the default.
      </p>
      <Card className="grid gap-4 p-5">
        <form onSubmit={submit} className="flex flex-wrap items-end gap-3">
          <div className="grid gap-1.5">
            <div className="flex items-center gap-1.5">
              <Label htmlFor="view-preview-address">Client address</Label>
              <HelpTip id="view-preview-address" label="Client address" />
            </div>
            <Input
              id="view-preview-address"
              className="w-64 font-mono"
              placeholder="192.168.10.7"
              value={address}
              onChange={(e) => setAddress(e.target.value)}
            />
          </div>
          <Button type="submit" disabled={preview.isPending || !address.trim()}>
            {preview.isPending ? "Checking…" : "Preview"}
          </Button>
        </form>
        <ViewErrorAlert error={preview.error} />
        {r && (
          <dl
            className="grid gap-x-6 gap-y-2 text-sm md:grid-cols-[10rem_1fr]"
            data-testid="view-preview-result"
          >
            <dt className="text-muted-foreground">Evaluated address</dt>
            <dd className="font-mono">{r.address}</dd>
            <dt className="text-muted-foreground">Selected view</dt>
            <dd data-testid="preview-view">
              {r.view.is_default ? "default" : r.view.name}
              {r.view.state === "staged" && " (staged: not served yet)"}
            </dd>
            <dt className="text-muted-foreground">Matched prefix</dt>
            <dd className="font-mono" data-testid="preview-cidr">
              {r.matched_cidr ?? (
                <span className="font-sans">
                  none, the default view serves this client
                </span>
              )}
            </dd>
            <dt className="text-muted-foreground">Query access</dt>
            <dd data-testid="preview-acl">
              {r.query_acl.allowed ? "allowed" : "refused"} by{" "}
              {r.query_acl.source === "zone"
                ? "the view's allowed query networks"
                : "the global authoritative access control"}
              {r.query_acl.cidrs.length > 0 && (
                <span className="font-mono text-xs">
                  {" "}
                  ({r.query_acl.cidrs.join(", ")})
                </span>
              )}
            </dd>
          </dl>
        )}
      </Card>
    </section>
  );
}

function BindingsSection({
  zone,
  views,
  reload,
}: {
  zone: Zone;
  views: View[];
  reload: () => Promise<unknown>;
}) {
  const canBind = useCan("bindZoneTransferKey");
  const canUnbind = useCan("unbindZoneTransferKey");
  const bindings = useZoneTransferBindings(zone.id);
  const keys = useTsigKeys();
  const bind = useBindZoneTransferKey(zone.id);
  const unbind = useUnbindZoneTransferKey(zone.id);
  const [viewId, setViewId] = useState("");
  const [keyId, setKeyId] = useState("");
  const keyName = (id: string) =>
    keys.data?.find((k) => k.id === id)?.name ?? id.slice(0, 8);
  const view = views.find((v) => v.id === viewId);
  const rows = bindings.data ?? [];

  return (
    <section aria-label="Transfer key bindings">
      <h2 className="mb-1 text-sm font-semibold">Transfer key bindings</h2>
      <p className="text-muted-foreground mb-3 max-w-prose text-sm">
        A secondary that pulls several views from one address tells them apart
        by TSIG key: a request signed with a bound key transfers only that view,
        still limited by the view's allowed transfer networks. A key binds to at
        most one view of the zone.
      </p>
      <Card className="grid gap-4 overflow-hidden pb-5">
        <Table aria-label="Bound transfer keys">
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>View</TableHead>
              <TableHead>Bound TSIG keys</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {views.map((v) => {
              const bound = rows.filter((b) => b.view_id === v.id);
              return (
                <TableRow key={v.id}>
                  <TableCell className="py-3 font-mono text-[13px]">
                    {v.name}
                  </TableCell>
                  <TableCell className="py-3">
                    {bound.length === 0 ? (
                      <span className="text-muted-foreground text-sm">
                        none
                      </span>
                    ) : (
                      <span className="flex flex-wrap gap-2">
                        {bound.map((b) => (
                          <Badge
                            key={b.key_id}
                            variant="outline"
                            className="gap-2 font-mono"
                          >
                            {keyName(b.key_id)}
                            {canUnbind && (
                              <button
                                type="button"
                                className="hover:text-destructive font-sans underline"
                                aria-label={`Unbind ${keyName(b.key_id)} from ${v.name}`}
                                disabled={unbind.isPending}
                                onClick={() =>
                                  unbind.mutate({ view: v, keyId: b.key_id })
                                }
                              >
                                Unbind
                              </button>
                            )}
                          </Badge>
                        ))}
                      </span>
                    )}
                  </TableCell>
                </TableRow>
              );
            })}
            {bindings.isPending && (
              <MessageRow colSpan={2}>Loading…</MessageRow>
            )}
          </TableBody>
        </Table>
        <div className="grid gap-3 px-5">
          <ErrorAlert error={bindings.error} prefix="Could not load bindings" />
          <ViewErrorAlert
            error={bind.error ?? unbind.error}
            onReload={() => {
              void reload();
              bind.reset();
              unbind.reset();
            }}
          />
          {canBind && (
            <div className="flex flex-wrap items-end gap-3">
              <div className="grid gap-1.5">
                <div className="flex items-center gap-1.5">
                  <Label htmlFor="view-bind-view">View</Label>
                  <HelpTip id="view-bind-view" label="View" />
                </div>
                <Select value={viewId} onValueChange={setViewId}>
                  <SelectTrigger id="view-bind-view" className="h-9 w-48">
                    <SelectValue placeholder="Choose a view" />
                  </SelectTrigger>
                  <SelectContent>
                    {views.map((v) => (
                      <SelectItem key={v.id} value={v.id}>
                        {v.name}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <div className="grid gap-1.5">
                <div className="flex items-center gap-1.5">
                  <Label htmlFor="view-bind-key">TSIG key</Label>
                  <HelpTip id="view-bind-key" label="TSIG key" />
                </div>
                <Select value={keyId} onValueChange={setKeyId}>
                  <SelectTrigger id="view-bind-key" className="h-9 w-64">
                    <SelectValue placeholder="Choose a TSIG key" />
                  </SelectTrigger>
                  <SelectContent>
                    {(keys.data ?? []).map((k) => (
                      <SelectItem key={k.id} value={k.id}>
                        {k.name}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <Button
                disabled={!view || !keyId || bind.isPending}
                onClick={() => view && bind.mutate({ view, keyId })}
              >
                {bind.isPending ? "Binding…" : "Bind key"}
              </Button>
            </div>
          )}
        </div>
      </Card>
    </section>
  );
}

function EngineGroupSection({
  zone,
  reload,
}: {
  zone: Zone;
  reload: () => Promise<unknown>;
}) {
  const canMove = useCan("setZoneEngineGroup");
  const groups = useEngineGroups();
  const refetchZone = useZone(zone.id).refetch;
  const [group, setGroup] = useState<string | null>(zone.engine_group_id);
  const [confirming, setConfirming] = useState(false);
  const dirty = group !== zone.engine_group_id;
  const name =
    group === null
      ? "all engine groups"
      : (groups.data?.find((g) => g.id === group)?.name ?? group);

  return (
    <section aria-label="Family engine group">
      <h2 className="mb-1 text-sm font-semibold">Engine group</h2>
      <p className="text-muted-foreground mb-3 max-w-prose text-sm">
        The default and every view are served by one engine group. Moving the
        zone moves all its views together.
      </p>
      <Card className="flex flex-wrap items-end gap-3 p-5">
        <div className="grid gap-1.5">
          <div className="flex items-center gap-1.5">
            <Label htmlFor="view-engine-group">Engine group</Label>
            <HelpTip id="view-engine-group" label="Engine group" />
          </div>
          <EngineGroupSelect
            id="view-engine-group"
            testId="view-engine-group"
            value={group}
            onChange={setGroup}
            disabled={!canMove}
            className="w-64"
          />
        </div>
        {canMove && (
          <Button disabled={!dirty} onClick={() => setConfirming(true)}>
            Change engine group
          </Button>
        )}
      </Card>
      {confirming && (
        <EngineGroupDialog
          family={zone}
          groupId={group}
          groupName={name}
          reload={async () => {
            const [fresh] = await Promise.all([refetchZone(), reload()]);
            setGroup(fresh.data?.engine_group_id ?? null);
          }}
          onClose={() => setConfirming(false)}
        />
      )}
    </section>
  );
}
