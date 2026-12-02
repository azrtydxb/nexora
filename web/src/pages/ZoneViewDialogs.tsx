import { useState, type FormEvent, type ReactNode } from "react";

import { type Schemas } from "@/api/client";
import {
  useActivateZoneView,
  useCreateZoneView,
  useDeleteZone,
  useDeleteZoneView,
  useSetZoneEngineGroup,
  useTsigKeys,
  useUpdateZoneView,
  useZoneView,
  useZoneViews,
} from "@/api/zones";
import { HelpTip } from "@/components/HelpTip";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { fqdn, splitList } from "@/lib/zoneRdataHints";
import {
  parseViewCidrs,
  validateViewCidrs,
  validateViewName,
} from "@/lib/viewCidr";
import { ViewErrorAlert } from "@/pages/ZoneViewErrors";

type Zone = Schemas["Zone"];
type View = Schemas["ZoneView"];

function Field({
  label,
  htmlFor,
  tip,
  hint,
  error,
  children,
}: {
  label: string;
  htmlFor: string;
  tip: ReactNode;
  hint?: string;
  error?: string | null;
  children: ReactNode;
}) {
  return (
    <div className="grid gap-1.5">
      <div className="flex items-center gap-1.5">
        <Label htmlFor={htmlFor}>{label}</Label>
        {tip}
      </div>
      {children}
      {hint && !error && (
        <p className="text-muted-foreground text-xs">{hint}</p>
      )}
      {error && (
        <p role="alert" className="text-destructive text-xs">
          {error}
        </p>
      )}
    </div>
  );
}

/** What a client that matches no named view is served; shown before a split is created or enabled. */
export function ExposureNotice() {
  return (
    <Alert data-testid="view-exposure-notice">
      <AlertDescription className="grid gap-1 text-xs">
        <p>
          <strong>
            The default view serves everyone a named view does not claim.
          </strong>{" "}
          It is not automatically public: listening interfaces, firewalls,
          delegation and query access still decide who can reach it. Never put
          private answers in the default view.
        </p>
        <p>
          Views are selected by the address a query arrives from. A recursive
          resolver, NAT or proxy shared by clients of different views hides the
          real client, so they all get the view of that address. Validating
          resolvers need one view per source address, because a resolver that
          caches answers of two views can fail DNSSEC validation.
        </p>
      </AlertDescription>
    </Alert>
  );
}

export function NewViewDialog({
  family,
  onClose,
}: {
  family: Zone;
  onClose: () => void;
}) {
  const create = useCreateZoneView(family.id);
  const keys = useTsigKeys();
  const [kind, setKind] = useState<"primary" | "secondary">("primary");
  const [start, setStart] = useState<"clone" | "empty">(
    family.kind === "primary" ? "clone" : "empty",
  );
  const [form, setForm] = useState({
    name: "",
    cidrs: "",
    nameservers: "",
    primaries: "",
    primary_key: "none",
  });
  const [checked, setChecked] = useState(false);
  const set = (k: keyof typeof form, v: string) =>
    setForm((f) => ({ ...f, [k]: v }));
  const nameProblem = checked ? validateViewName(form.name.trim()) : null;
  const cidrProblem = checked ? validateViewCidrs(form.cidrs) : null;

  function submit(e: FormEvent) {
    e.preventDefault();
    setChecked(true);
    if (validateViewName(form.name.trim()) || validateViewCidrs(form.cidrs))
      return;
    const base = { name: form.name.trim(), cidrs: parseViewCidrs(form.cidrs) };
    const body: Schemas["ZoneViewCreate"] =
      kind === "secondary"
        ? {
            ...base,
            kind,
            clone_default: false,
            primaries: splitList(form.primaries).map((address) => ({
              address,
              tsig_key_id:
                form.primary_key === "none" ? null : form.primary_key,
            })),
          }
        : start === "clone"
          ? { ...base, kind, clone_default: true }
          : {
              ...base,
              kind,
              clone_default: false,
              nameservers: splitList(form.nameservers).map(fqdn),
            };
    create.mutate(body, { onSuccess: onClose });
  }

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>New view</DialogTitle>
          <DialogDescription>
            A named view has its own records, serial and signing for the clients
            whose address matches its prefixes. It stays staged, and its clients
            keep getting the default, until you activate it.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={submit} className="grid gap-4" noValidate>
          <div className="grid grid-cols-[1fr_9rem] gap-4">
            <Field
              label="View name"
              htmlFor="view-name"
              tip={<HelpTip id="view-name" label="View name" />}
              hint="Lowercase letters, digits and hyphens."
              error={nameProblem}
            >
              <Input
                id="view-name"
                className="font-mono"
                placeholder="internal"
                maxLength={63}
                value={form.name}
                onChange={(e) => set("name", e.target.value)}
              />
            </Field>
            <Field
              label="View kind"
              htmlFor="view-kind"
              tip={<HelpTip id="view-kind" label="View kind" />}
            >
              <Select
                value={kind}
                onValueChange={(v) => setKind(v as typeof kind)}
              >
                <SelectTrigger id="view-kind" className="h-9">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="primary">Primary</SelectItem>
                  <SelectItem value="secondary">Secondary</SelectItem>
                </SelectContent>
              </Select>
            </Field>
          </div>
          <Field
            label="Client prefixes"
            htmlFor="view-cidrs"
            tip={<HelpTip id="view-cidrs" label="Client prefixes" />}
            hint="One per line, for example 192.168.10.0/24 or fd20::/48."
            error={cidrProblem}
          >
            <Textarea
              id="view-cidrs"
              className="font-mono"
              rows={4}
              placeholder={"192.168.10.0/24\nfd20::/48"}
              value={form.cidrs}
              onChange={(e) => set("cidrs", e.target.value)}
            />
          </Field>
          {kind === "primary" ? (
            <>
              <Field
                label="Start from"
                htmlFor="view-start"
                tip={<HelpTip id="view-start" label="Start from" />}
                hint={
                  start === "clone"
                    ? "Copies the default's records once; the two views are independent afterwards."
                    : "Starts with only the SOA and the name servers below."
                }
              >
                <Select
                  value={start}
                  onValueChange={(v) => setStart(v as typeof start)}
                  disabled={family.kind !== "primary"}
                >
                  <SelectTrigger id="view-start" className="h-9">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="clone">
                      Copy the default's records
                    </SelectItem>
                    <SelectItem value="empty">Empty view</SelectItem>
                  </SelectContent>
                </Select>
              </Field>
              {start === "empty" && (
                <Field
                  label="Name servers"
                  htmlFor="view-nameservers"
                  tip={<HelpTip id="view-nameservers" label="Name servers" />}
                  hint="Apex NS targets, separated by commas."
                >
                  <Input
                    id="view-nameservers"
                    className="font-mono"
                    placeholder="ns1.example.com."
                    value={form.nameservers}
                    onChange={(e) => set("nameservers", e.target.value)}
                  />
                </Field>
              )}
            </>
          ) : (
            <div className="grid grid-cols-[1fr_11rem] gap-4">
              <Field
                label="View primaries"
                htmlFor="view-primaries"
                tip={<HelpTip id="view-primaries" label="View primaries" />}
                hint="ip:port, separated by commas."
              >
                <Input
                  id="view-primaries"
                  className="font-mono"
                  placeholder="192.0.2.53:53"
                  value={form.primaries}
                  onChange={(e) => set("primaries", e.target.value)}
                />
              </Field>
              <Field
                label="View transfer key"
                htmlFor="view-primary-key"
                tip={
                  <HelpTip id="view-primary-key" label="View transfer key" />
                }
              >
                <Select
                  value={form.primary_key}
                  onValueChange={(v) => set("primary_key", v)}
                >
                  <SelectTrigger id="view-primary-key" className="h-9">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="none">None</SelectItem>
                    {(keys.data ?? []).map((k) => (
                      <SelectItem key={k.id} value={k.id}>
                        {k.name}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </Field>
            </div>
          )}
          <ExposureNotice />
          <ViewErrorAlert error={create.error} />
          <DialogFooter className="gap-2 pt-2">
            <Button type="button" variant="outline" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={create.isPending}>
              {create.isPending ? "Creating…" : "Create view"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/**
 * Rename a view and replace its prefixes. The form starts from the view as the server has it now
 * (getZoneView); a stale revision offers a reload, which refetches it and restarts the form.
 */
export function EditViewDialog({
  family,
  viewId,
  onClose,
}: {
  family: Zone;
  viewId: string;
  onClose: () => void;
}) {
  const q = useZoneView(family.id, viewId);
  if (!q.data)
    return (
      <Dialog open onOpenChange={(open) => !open && onClose()}>
        <DialogContent className="max-h-[90vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>Edit view</DialogTitle>
            <DialogDescription>
              {q.error ? "Could not load the view." : "Loading…"}
            </DialogDescription>
          </DialogHeader>
          <ViewErrorAlert error={q.error} />
        </DialogContent>
      </Dialog>
    );
  return (
    <EditViewForm
      key={q.data.revision}
      family={family}
      view={q.data}
      reload={() => void q.refetch()}
      onClose={onClose}
    />
  );
}

function EditViewForm({
  family,
  view,
  reload,
  onClose,
}: {
  family: Zone;
  view: View;
  reload: () => void;
  onClose: () => void;
}) {
  const update = useUpdateZoneView(family.id);
  const [form, setForm] = useState({
    name: view.name,
    cidrs: view.match_cidrs.join("\n"),
  });
  const [checked, setChecked] = useState(false);
  const nameProblem = checked ? validateViewName(form.name.trim()) : null;
  const cidrProblem = checked ? validateViewCidrs(form.cidrs) : null;

  function submit(e: FormEvent) {
    e.preventDefault();
    setChecked(true);
    if (validateViewName(form.name.trim()) || validateViewCidrs(form.cidrs))
      return;
    update.mutate(
      {
        viewId: view.id,
        body: {
          revision: view.revision,
          name: form.name.trim(),
          cidrs: parseViewCidrs(form.cidrs),
        },
      },
      { onSuccess: onClose },
    );
  }

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Edit view {view.name}</DialogTitle>
          <DialogDescription>
            Changing the prefixes moves clients between views at once. Records
            and the DNS serial are not touched.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={submit} className="grid gap-4" noValidate>
          <Field
            label="View name"
            htmlFor="view-name"
            tip={<HelpTip id="view-name" label="View name" />}
            error={nameProblem}
          >
            <Input
              id="view-name"
              className="font-mono"
              maxLength={63}
              value={form.name}
              onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))}
            />
          </Field>
          <Field
            label="Client prefixes"
            htmlFor="view-cidrs"
            tip={<HelpTip id="view-cidrs" label="Client prefixes" />}
            hint="One per line."
            error={cidrProblem}
          >
            <Textarea
              id="view-cidrs"
              className="font-mono"
              rows={4}
              value={form.cidrs}
              onChange={(e) =>
                setForm((f) => ({ ...f, cidrs: e.target.value }))
              }
            />
          </Field>
          <ViewErrorAlert error={update.error} onReload={reload} />
          <DialogFooter className="gap-2 pt-2">
            <Button type="button" variant="outline" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={update.isPending}>
              {update.isPending ? "Saving…" : "Save view"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** Activation shows the exposure notice first, then the structured refusal when the gate says no. */
export function ActivateViewDialog({
  family,
  view,
  reload,
  onClose,
}: {
  family: Zone;
  view: View;
  reload: () => Promise<unknown>;
  onClose: () => void;
}) {
  const activate = useActivateZoneView(family.id);
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Activate view {view.name}</DialogTitle>
          <DialogDescription>
            Clients in {view.match_cidrs.join(", ")} will be served this view's
            records. Everyone else keeps getting the default view.
          </DialogDescription>
        </DialogHeader>
        <ExposureNotice />
        <ViewErrorAlert
          error={activate.error}
          onReload={() => {
            void reload();
            activate.reset();
          }}
        />
        <DialogFooter className="gap-2">
          <Button variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button
            data-testid="confirm-activate"
            disabled={activate.isPending}
            onClick={() => activate.mutate(view, { onSuccess: onClose })}
          >
            {activate.isPending ? "Activating…" : "Activate view"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function DeleteViewDialog({
  family,
  view,
  reload,
  onClose,
}: {
  family: Zone;
  view: View;
  reload: () => Promise<unknown>;
  onClose: () => void;
}) {
  const del = useDeleteZoneView(family.id);
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Delete view {view.name}</DialogTitle>
          <DialogDescription>
            Deletes the view with its records, keys and settings. Clients in{" "}
            {view.match_cidrs.join(", ")} are served by the next view that
            matches them, or by the default view.
          </DialogDescription>
        </DialogHeader>
        <ViewErrorAlert
          error={del.error}
          onReload={() => {
            void reload();
            del.reset();
          }}
        />
        <DialogFooter className="gap-2">
          <Button variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="destructive"
            data-testid="confirm-delete"
            disabled={del.isPending}
            onClick={() => del.mutate(view, { onSuccess: onClose })}
          >
            {del.isPending ? "Deleting…" : "Delete view"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Moves the whole family to another engine group, after a confirmation. */
export function EngineGroupDialog({
  family,
  groupId,
  groupName,
  reload,
  onClose,
}: {
  family: Zone;
  groupId: string | null;
  groupName: string;
  reload: () => Promise<unknown>;
  onClose: () => void;
}) {
  const move = useSetZoneEngineGroup(family.id);
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Change engine group</DialogTitle>
          <DialogDescription>
            Move {family.name} and all its views to {groupName}? Every view
            shares one engine group. Engines of the new group must support split
            DNS before an active view can be served there.
          </DialogDescription>
        </DialogHeader>
        <ViewErrorAlert
          error={move.error}
          onReload={() => {
            void reload();
            move.reset();
          }}
        />
        <DialogFooter className="gap-2">
          <Button variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button
            data-testid="confirm-engine-group"
            disabled={move.isPending}
            onClick={() =>
              move.mutate(
                { revision: family.revision, engineGroupId: groupId },
                { onSuccess: onClose },
              )
            }
          >
            {move.isPending ? "Moving…" : "Move zone"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/**
 * Deleting a zone. A default zone with named views is refused by the server (family_has_views)
 * unless the delete cascades, so the dialog lists the views and asks for an explicit confirmation
 * of the cascade, up front when the zone is known to have views and after the refusal otherwise.
 */
export function DeleteZoneDialog({
  zone,
  onDeleted,
  onClose,
}: {
  zone: Zone;
  onDeleted: () => void;
  onClose: () => void;
}) {
  const del = useDeleteZone();
  const cascade = zone.view_count > 0;
  const refused = del.error?.code === "family_has_views";
  const showCascade = cascade || refused;
  const views = useZoneViews(zone.id, showCascade);
  const named = (views.data ?? []).filter((v) => !v.is_default);
  const count = showCascade && views.data ? named.length : zone.view_count;

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Delete zone</DialogTitle>
          <DialogDescription>
            {showCascade
              ? `${zone.name} has named views. Deleting it also deletes every view below, with their records, keys and settings. Engines stop answering for all of them once they apply the new configuration.`
              : `Delete ${zone.name} with all its records, keys and settings? Engines stop answering for it once they apply the new configuration.`}
          </DialogDescription>
        </DialogHeader>
        {showCascade && (
          <ul
            className="grid gap-1 rounded-md border p-3 text-sm"
            data-testid="cascade-views"
            aria-label="Views that will be deleted"
          >
            {named.map((v) => (
              <li key={v.id} className="flex justify-between gap-3">
                <span className="font-mono">{v.name}</span>
                <span className="text-muted-foreground font-mono text-xs">
                  {v.match_cidrs.join(", ")}
                </span>
              </li>
            ))}
            {views.isPending && (
              <li className="text-muted-foreground">Loading…</li>
            )}
          </ul>
        )}
        <ViewErrorAlert error={del.error} />
        <DialogFooter className="gap-2">
          <Button variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="destructive"
            data-testid="confirm-delete"
            disabled={del.isPending || (showCascade && views.isPending)}
            onClick={() =>
              // After a family_has_views refusal the dialog lists the views and the button names
              // them: the next click is the explicit cascade confirmation.
              del.mutate(
                { zone, cascade: showCascade },
                { onSuccess: onDeleted },
              )
            }
          >
            {del.isPending
              ? "Deleting…"
              : showCascade
                ? `Delete zone and ${count} view${count === 1 ? "" : "s"}`
                : "Delete zone"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
