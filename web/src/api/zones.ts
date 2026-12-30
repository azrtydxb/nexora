import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";

import { api, ApiError, unwrap, type Schemas } from "@/api/client";
import { apiBase } from "@/lib/basePath";

type Zone = Schemas["Zone"];

type StructuredBody = Partial<
  Schemas["ViewConflictError"] & Schemas["DnssecConflictError"]
>;

/**
 * An ApiError that keeps the structured parts of a split-DNS or DNSSEC 409: the capability
 * blockers (split_dns_incompatible), the trust cells (dnssec_trust) and the conflicting views
 * (dnssec_algorithm_mismatch).
 */
export class StructuredApiError extends ApiError {
  blockers: Schemas["SplitDNSBlocker"][];
  cells: Schemas["DnssecTrustCell"][];
  conflicts: Schemas["DnssecAlgorithmConflict"][];
  requestedAlgorithm?: number;

  constructor(
    status: number,
    code: string,
    message: string,
    body: StructuredBody,
  ) {
    super(status, code, message);
    this.name = "StructuredApiError";
    this.blockers = body.blockers ?? [];
    this.cells = body.cells ?? [];
    this.conflicts = body.conflicts ?? [];
    this.requestedAlgorithm = body.requested_algorithm;
  }
}

/** Like unwrap, but the thrown error keeps blockers, cells and conflicts. */
function unwrapStructured<T>(r: {
  data?: T;
  error?: unknown;
  response: Response;
}): T {
  if (!r.response.ok) {
    const e = (r.error ?? {}) as {
      code?: string;
      message?: string;
    } & StructuredBody;
    throw new StructuredApiError(
      r.response.status,
      e.code ?? "http_error",
      e.message ?? `${r.response.status} ${r.response.statusText}`,
      e,
    );
  }
  return r.data as T;
}

/** Records of one zone shown per page; "Load more" fetches the next. */
export const recordPageSize = 200;

// Record, import and DNSSEC changes bump the zone revision and serial: waiting for the refetch keeps
// the revision later forms send current.
const refreshZone = (qc: QueryClient, zoneId: string) =>
  Promise.all([
    qc.invalidateQueries({ queryKey: ["zones", zoneId] }),
    qc.invalidateQueries({ queryKey: ["zones"], exact: true }),
  ]);

export function useZones() {
  return useQuery({
    queryKey: ["zones"],
    queryFn: async () => unwrap(await api.GET("/zones")),
    refetchInterval: 15_000,
  });
}

export function useZone(zoneId: string) {
  return useQuery({
    queryKey: ["zones", zoneId],
    queryFn: async () =>
      unwrap(
        await api.GET("/zones/{zoneId}", { params: { path: { zoneId } } }),
      ),
  });
}

export function useCreateZone() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (body: Schemas["ZoneCreate"]) =>
      unwrap(await api.POST("/zones", { body })),
    onSuccess: (z) => {
      qc.setQueryData(["zones", z.id], z);
      return qc.invalidateQueries({ queryKey: ["zones"], exact: true });
    },
  });
}

export function useUpdateZone(zoneId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (body: Schemas["ZoneUpdate"]) =>
      unwrap(
        await api.PATCH("/zones/{zoneId}", {
          params: { path: { zoneId } },
          body,
        }),
      ),
    onSuccess: (z) => {
      qc.setQueryData(["zones", zoneId], z);
      return Promise.all([
        qc.invalidateQueries({ queryKey: ["zones"], exact: true }),
        qc.invalidateQueries({ queryKey: ["catalog-zones"] }),
      ]);
    },
  });
}

export function useDeleteZone() {
  const qc = useQueryClient();
  return useMutation<void, ApiError, { zone: Zone; cascade?: boolean }>({
    mutationFn: async ({ zone, cascade }) =>
      unwrap(
        await api.DELETE("/zones/{zoneId}", {
          params: {
            path: { zoneId: zone.id },
            query: {
              revision: zone.revision,
              ...(cascade ? { cascade: true } : {}),
            },
          },
        }),
      ),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["zones"], exact: true }),
  });
}

export function useRefreshZone(zoneId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async () =>
      unwrap(
        await api.POST("/zones/{zoneId}/refresh", {
          params: { path: { zoneId } },
        }),
      ),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["zones", zoneId] }),
  });
}

/** Pages through a zone's records ordered by owner and type; name is an exact absolute owner. */
export function useRecords(
  zoneId: string,
  filter: { name?: string; type?: string },
) {
  return useInfiniteQuery({
    queryKey: ["zones", zoneId, "records", filter],
    queryFn: async ({ pageParam }) =>
      unwrap(
        await api.GET("/zones/{zoneId}/records", {
          params: {
            path: { zoneId },
            query: {
              name: filter.name || undefined,
              type: filter.type || undefined,
              cursor: pageParam,
              limit: recordPageSize,
            },
          },
        }),
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next_cursor ?? undefined,
  });
}

/** The current records at one owner and type, fetched on demand (the conflict dialog). */
export async function fetchRecordSet(
  zoneId: string,
  name: string,
  type: string,
): Promise<Schemas["Record"][]> {
  const page = unwrap(
    await api.GET("/zones/{zoneId}/records", {
      params: { path: { zoneId }, query: { name, type } },
    }),
  );
  return page.items;
}

export function useSaveRecord(zoneId: string) {
  const qc = useQueryClient();
  return useMutation<
    Schemas["Record"],
    ApiError,
    { id?: string; revision?: number; input: Schemas["RecordInput"] }
  >({
    mutationFn: async ({ id, revision, input }) =>
      id === undefined
        ? unwrap(
            await api.POST("/zones/{zoneId}/records", {
              params: { path: { zoneId } },
              body: input,
            }),
          )
        : unwrap(
            await api.PUT("/zones/{zoneId}/records/{recordId}", {
              params: { path: { zoneId, recordId: id } },
              body: { ...input, revision: revision ?? 0 },
            }),
          ),
    onSuccess: () => refreshZone(qc, zoneId),
  });
}

export function useDeleteRecord(zoneId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (r: Schemas["Record"]) =>
      unwrap(
        await api.DELETE("/zones/{zoneId}/records/{recordId}", {
          params: {
            path: { zoneId, recordId: r.id },
            query: { revision: r.revision },
          },
        }),
      ),
    onSuccess: () => refreshZone(qc, zoneId),
  });
}

export function useImportZoneFile(zoneId: string) {
  const qc = useQueryClient();
  return useMutation<
    Schemas["ZoneImportResult"],
    ApiError,
    Schemas["ZoneImport"]
  >({
    mutationFn: async (body) =>
      unwrap(
        await api.POST("/zones/{zoneId}/import", {
          params: { path: { zoneId } },
          body,
        }),
      ),
    onSuccess: (res) => {
      qc.setQueryData(["zones", zoneId], res.zone);
      return refreshZone(qc, zoneId);
    },
  });
}

/** Downloads the zone as a BIND master file named "<zone>zone". */
export async function downloadZoneFile(zone: Zone): Promise<void> {
  // openapi-fetch would parse the text/plain body; a plain fetch keeps it as a Blob.
  const res = await fetch(`${apiBase}/zones/${zone.id}/export`, {
    credentials: "same-origin",
  });
  if (!res.ok) {
    const e = (await res.json().catch(() => null)) as {
      code?: string;
      message?: string;
    } | null;
    throw new ApiError(
      res.status,
      e?.code ?? "http_error",
      e?.message ?? `${res.status} ${res.statusText}`,
    );
  }
  const url = URL.createObjectURL(await res.blob());
  try {
    const a = document.createElement("a");
    a.href = url;
    a.download = `${zone.name}zone`;
    document.body.appendChild(a);
    a.click();
    a.remove();
  } finally {
    // The click starts the download synchronously; the URL can go once it has.
    window.setTimeout(() => URL.revokeObjectURL(url), 10_000);
  }
}

export function useZoneDnssec(zoneId: string) {
  return useQuery({
    queryKey: ["zones", zoneId, "dnssec"],
    queryFn: async () =>
      unwrap(
        await api.GET("/zones/{zoneId}/dnssec", {
          params: { path: { zoneId } },
        }),
      ),
  });
}

function useDnssecMutation<T>(
  zoneId: string,
  call: (body: T) => Promise<Schemas["ZoneDnssec"]>,
) {
  const qc = useQueryClient();
  return useMutation<Schemas["ZoneDnssec"], ApiError, T>({
    mutationFn: call,
    onSuccess: (v) => {
      qc.setQueryData(["zones", zoneId, "dnssec"], v);
      return refreshZone(qc, zoneId);
    },
  });
}

export function useUpdateZoneDnssec(zoneId: string) {
  return useDnssecMutation(zoneId, async (body: Schemas["ZoneDnssecUpdate"]) =>
    unwrapStructured(
      await api.PUT("/zones/{zoneId}/dnssec", {
        params: { path: { zoneId } },
        body,
      }),
    ),
  );
}

export function useStartKeyRollover(zoneId: string) {
  return useDnssecMutation(zoneId, async (role: "zsk" | "ksk") =>
    unwrap(
      await api.POST("/zones/{zoneId}/dnssec/rollovers", {
        params: { path: { zoneId } },
        body: { role },
      }),
    ),
  );
}

export function useConfirmKskDs(zoneId: string) {
  return useDnssecMutation(zoneId, async (keyId: string) =>
    unwrap(
      await api.POST("/zones/{zoneId}/dnssec/rollovers/ds-published", {
        params: { path: { zoneId } },
        body: { key_id: keyId },
      }),
    ),
  );
}

export function useTsigKeys() {
  return useQuery({
    queryKey: ["tsig-keys"],
    queryFn: async () => unwrap(await api.GET("/tsig-keys")),
  });
}

export function useCreateTsigKey() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (body: Schemas["TsigKeyCreate"]) =>
      unwrap(await api.POST("/tsig-keys", { body })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["tsig-keys"] }),
  });
}

export function useDeleteTsigKey() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (k: Schemas["TsigKey"]) =>
      unwrap(
        await api.DELETE("/tsig-keys/{keyId}", {
          params: { path: { keyId: k.id }, query: { revision: k.revision } },
        }),
      ),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["tsig-keys"] }),
  });
}

// Split-horizon views. A zone family is a default zone plus named views. The calls below take the
// default zone's ID as familyId; each view is a concrete zone with its own ID and revision.

type View = Schemas["ZoneView"];

/** Everything a view or binding change can move: the family's queries and the zones table. */
const refreshFamily = (qc: QueryClient, familyId: string) =>
  Promise.all([
    qc.invalidateQueries({ queryKey: ["zones", familyId] }),
    qc.invalidateQueries({ queryKey: ["zones"], exact: true }),
  ]);

export function useZoneViews(familyId: string, enabled = true) {
  return useQuery({
    queryKey: ["zones", familyId, "views"],
    enabled,
    queryFn: async () =>
      unwrapStructured(
        await api.GET("/zones/{zoneId}/views", {
          params: { path: { zoneId: familyId } },
        }),
      ).items,
  });
}

/**
 * One view, fetched fresh each time it is observed: the edit dialog works from the revision the
 * server has now, not from the list's, and a reload after a conflict refetches it.
 */
export function useZoneView(familyId: string, viewId: string) {
  return useQuery({
    queryKey: ["zone-view", familyId, viewId],
    gcTime: 0,
    refetchOnWindowFocus: false,
    queryFn: async () =>
      unwrapStructured(
        await api.GET("/zones/{zoneId}/views/{viewId}", {
          params: { path: { zoneId: familyId, viewId } },
        }),
      ),
  });
}

export function useCreateZoneView(familyId: string) {
  const qc = useQueryClient();
  return useMutation<View, StructuredApiError, Schemas["ZoneViewCreate"]>({
    mutationFn: async (body) =>
      unwrapStructured(
        await api.POST("/zones/{zoneId}/views", {
          params: { path: { zoneId: familyId } },
          body,
        }),
      ),
    onSuccess: () => refreshFamily(qc, familyId),
  });
}

export function useUpdateZoneView(familyId: string) {
  const qc = useQueryClient();
  return useMutation<
    View,
    StructuredApiError,
    { viewId: string; body: Schemas["ZoneViewUpdate"] }
  >({
    mutationFn: async ({ viewId, body }) =>
      unwrapStructured(
        await api.PATCH("/zones/{zoneId}/views/{viewId}", {
          params: { path: { zoneId: familyId, viewId } },
          body,
        }),
      ),
    onSuccess: () => refreshFamily(qc, familyId),
  });
}

export function useDeleteZoneView(familyId: string) {
  const qc = useQueryClient();
  return useMutation<void, StructuredApiError, View>({
    mutationFn: async (view) =>
      unwrapStructured(
        await api.DELETE("/zones/{zoneId}/views/{viewId}", {
          params: {
            path: { zoneId: familyId, viewId: view.id },
            query: { revision: view.revision },
          },
        }),
      ),
    onSuccess: () => refreshFamily(qc, familyId),
  });
}

export function useActivateZoneView(familyId: string) {
  const qc = useQueryClient();
  return useMutation<View, StructuredApiError, View>({
    mutationFn: async (view) =>
      unwrapStructured(
        await api.POST("/zones/{zoneId}/views/{viewId}/activate", {
          params: { path: { zoneId: familyId, viewId: view.id } },
          body: { revision: view.revision },
        }),
      ),
    // A refused activation still moved nothing, but a stale revision is cured by the refetch.
    onSettled: () => refreshFamily(qc, familyId),
  });
}

export function usePreviewZoneView(familyId: string) {
  return useMutation<Schemas["ZoneViewPreview"], StructuredApiError, string>({
    mutationFn: async (address) =>
      unwrapStructured(
        await api.POST("/zones/{zoneId}/views/preview", {
          params: { path: { zoneId: familyId } },
          body: { address },
        }),
      ),
  });
}

export function useZoneTransferBindings(familyId: string) {
  return useQuery({
    queryKey: ["zones", familyId, "transfer-bindings"],
    queryFn: async () =>
      unwrapStructured(
        await api.GET("/zones/{zoneId}/transfer-bindings", {
          params: { path: { zoneId: familyId } },
        }),
      ).items,
  });
}

export function useBindZoneTransferKey(familyId: string) {
  const qc = useQueryClient();
  return useMutation<View, StructuredApiError, { view: View; keyId: string }>({
    mutationFn: async ({ view, keyId }) =>
      unwrapStructured(
        await api.PUT("/zones/{zoneId}/views/{viewId}/transfer-keys/{keyId}", {
          params: { path: { zoneId: familyId, viewId: view.id, keyId } },
          body: { revision: view.revision },
        }),
      ),
    onSuccess: () => refreshFamily(qc, familyId),
  });
}

export function useUnbindZoneTransferKey(familyId: string) {
  const qc = useQueryClient();
  return useMutation<View, StructuredApiError, { view: View; keyId: string }>({
    mutationFn: async ({ view, keyId }) =>
      unwrapStructured(
        await api.DELETE(
          "/zones/{zoneId}/views/{viewId}/transfer-keys/{keyId}",
          {
            params: {
              path: { zoneId: familyId, viewId: view.id, keyId },
              query: { revision: view.revision },
            },
          },
        ),
      ),
    onSuccess: () => refreshFamily(qc, familyId),
  });
}

/** Moves the whole family to one engine group, at the default zone's revision. */
export function useSetZoneEngineGroup(familyId: string) {
  const qc = useQueryClient();
  return useMutation<
    View[],
    StructuredApiError,
    { revision: number; engineGroupId: string | null }
  >({
    mutationFn: async ({ revision, engineGroupId }) =>
      unwrapStructured(
        await api.PUT("/zones/{zoneId}/engine-group", {
          params: { path: { zoneId: familyId } },
          body: { revision, engine_group_id: engineGroupId },
        }),
      ).items,
    onSuccess: () => refreshFamily(qc, familyId),
  });
}

export function useZoneFamilyDs(familyId: string) {
  return useQuery({
    queryKey: ["zones", familyId, "family-ds"],
    queryFn: async () =>
      unwrapStructured(
        await api.GET("/zones/{zoneId}/dnssec/family-ds", {
          params: { path: { zoneId: familyId } },
        }),
      ),
  });
}

export function useZoneDnssecTrust(familyId: string) {
  return useQuery({
    queryKey: ["zones", familyId, "dnssec-trust"],
    queryFn: async () =>
      unwrapStructured(
        await api.GET("/zones/{zoneId}/dnssec/trust", {
          params: { path: { zoneId: familyId } },
        }),
      ),
  });
}

export function useAcknowledgeExternalParent(familyId: string) {
  const qc = useQueryClient();
  return useMutation<Schemas["DnssecTrust"], StructuredApiError, number>({
    mutationFn: async (revision) =>
      unwrapStructured(
        await api.POST("/zones/{zoneId}/dnssec/acknowledge-external-parent", {
          params: { path: { zoneId: familyId } },
          body: { revision },
        }),
      ),
    onSuccess: (t) => {
      qc.setQueryData(["zones", familyId, "dnssec-trust"], t);
      return refreshFamily(qc, familyId);
    },
  });
}
