import type { Page } from "@playwright/test";
import { test, expect, env, login, logout } from "../fixtures";

// Split-horizon DNS views (issue #107, S-6). TestGUICoverage counts the browser requests of this file:
// listZoneViews, createZoneView, previewZoneView, getZoneView, updateZoneView, deleteZoneView,
// activateZoneView, bindZoneTransferKey, unbindZoneTransferKey, listZoneTransferKeys,
// setZoneEngineGroup, getZoneFamilyDs, getZoneDnssecTrust, acknowledgeZoneExternalParent, and
// deleteZone with cascade. Seeding through page.request is not a browser request and is used only for
// setup (zones, the engine group) and for the competing writer of the conflict case.

const zoneIdOf = (page: Page) =>
  page.url().split("/zones/")[1]!.split(/[/?#]/)[0]!;

async function seedZone(page: Page, name: string): Promise<string> {
  const res = await page.request.post("/api/v1/zones", {
    data: {
      name,
      kind: "primary",
      default_ttl: 3600,
      soa: { mname: `ns1.${name}`, rname: `hostmaster.${name}` },
      nameservers: [`ns1.${name}`],
    },
  });
  expect(res.status()).toBe(201);
  return ((await res.json()) as { id: string }).id;
}

async function seedView(
  page: Page,
  zoneId: string,
  name: string,
  cidrs: string[],
) {
  const res = await page.request.post(`/api/v1/zones/${zoneId}/views`, {
    data: { name, cidrs, kind: "primary", clone_default: true },
  });
  expect(res.status()).toBe(201);
  return (await res.json()) as { id: string; revision: number };
}

async function dropZone(page: Page, zoneId: string) {
  const z = await (await page.request.get(`/api/v1/zones/${zoneId}`)).json();
  const res = await page.request.delete(
    `/api/v1/zones/${zoneId}?revision=${z.revision}&cascade=true`,
    { headers: { "Content-Type": "application/json" } },
  );
  expect(res.status()).toBe(204);
}

test("admin creates, previews, edits, binds, activates and deletes views, and reads the family DNSSEC state", async ({
  page,
}) => {
  await login(
    page,
    env("NEXORA_E2E_ADMIN_USER"),
    env("NEXORA_E2E_ADMIN_PASSWORD"),
  );
  const suffix = Date.now();
  const zone = `views-${suffix}.test.`;
  const keyName = `views-key-${suffix}.`;
  const groupName = `views-${suffix}`;

  // Setup: a second engine group to move the family to. Admin, because TSIG keys are admin-only.
  const group = await page.request.post("/api/v1/engine-groups", {
    data: { name: groupName },
  });
  expect(group.status()).toBe(201);

  await page.getByTestId("nav-zones").click();
  await page.getByRole("link", { name: "TSIG keys" }).click();
  await page.getByRole("button", { name: "New TSIG key" }).click();
  const newKey = page.getByRole("dialog", { name: "New TSIG key" });
  await newKey.getByLabel("Key name", { exact: true }).fill(keyName);
  await newKey.getByRole("button", { name: "Create" }).click();
  await expect(newKey).toContainText("This secret is shown once");
  await newKey.getByRole("button", { name: "Done" }).click();

  await page.getByTestId("nav-zones").click();
  await page.getByRole("button", { name: "New zone" }).click();
  const create = page.getByRole("dialog", { name: "New zone" });
  await create.getByLabel("Zone name", { exact: true }).fill(zone);
  await create
    .getByLabel("Primary name server", { exact: true })
    .fill(`ns1.${zone}`);
  await create
    .getByLabel("Responsible mailbox", { exact: true })
    .fill(`hostmaster.${zone}`);
  await create.getByLabel("Name servers", { exact: true }).fill(`ns1.${zone}`);
  await create.getByRole("button", { name: "Create" }).click();
  await expect(page.getByRole("heading", { name: zone })).toBeVisible();
  const zoneId = zoneIdOf(page);

  // A record in the default view, so the clone has something to copy.
  await page.getByRole("button", { name: "Add record" }).click();
  const editor = page.getByRole("dialog", { name: "Record" });
  await editor.getByLabel("Name", { exact: true }).fill("app");
  await editor.getByLabel("Type", { exact: true }).click();
  await page.getByRole("option", { name: "A", exact: true }).click();
  await editor.getByLabel("Data", { exact: true }).fill("203.0.113.50");
  await editor.getByRole("button", { name: "Save" }).click();
  await expect(
    page.getByRole("row", { name: /app.*203\.0\.113\.50/ }),
  ).toBeVisible();

  // listZoneViews: the default is listed first, with no named view yet.
  await page.getByRole("tab", { name: "Views" }).click();
  const table = page.getByRole("table", { name: "Zone views" });
  await expect(table).toContainText("Default view");
  await expect(table).toContainText("No named views");

  // createZoneView: client-side checks stop bad input before any request is sent.
  await page.getByRole("button", { name: "New view" }).click();
  const nv = page.getByRole("dialog", { name: "New view" });
  await expect(nv.getByTestId("view-exposure-notice")).toContainText(
    "default view serves everyone",
  );
  await nv.getByLabel("View name", { exact: true }).fill("Bad Name");
  await nv.getByLabel("Client prefixes", { exact: true }).fill("10.0.0.1");
  await nv.getByRole("button", { name: "Create view" }).click();
  await expect(nv).toContainText("Use 1-63 lowercase");
  await expect(nv).toContainText("write a prefix such as");
  await nv
    .getByLabel("Client prefixes", { exact: true })
    .fill("::ffff:10.0.0.0/104");
  await nv.getByRole("button", { name: "Create view" }).click();
  await expect(nv).toContainText("use IPv4 notation");

  // A valid view, cloned from the default.
  await nv.getByLabel("View name", { exact: true }).fill("internal");
  await nv
    .getByLabel("Client prefixes", { exact: true })
    .fill("192.168.10.0/24\nfd20::/48");
  await nv.getByRole("button", { name: "Create view" }).click();
  const internal = page.getByTestId("view-row-internal");
  await expect(internal).toContainText("192.168.10.0/24, fd20::/48");
  await expect(internal).toContainText("staged");
  await expect(internal).toContainText("Primary");

  // The server is authoritative: duplicate prefix, then a taken name, with clear messages.
  await page.getByRole("button", { name: "New view" }).click();
  const second = page.getByRole("dialog", { name: "New view" });
  await second.getByLabel("View name", { exact: true }).fill("vpn");
  await second
    .getByLabel("Client prefixes", { exact: true })
    .fill("192.168.10.0/24");
  await second.getByRole("button", { name: "Create view" }).click();
  await expect(second.getByTestId("view-error")).toHaveAttribute(
    "data-code",
    "duplicate_prefix",
  );
  await expect(second.getByTestId("view-error")).toContainText(
    "already assigned",
  );
  await second.getByLabel("View name", { exact: true }).fill("internal");
  await second
    .getByLabel("Client prefixes", { exact: true })
    .fill("10.9.0.0/16");
  await second.getByRole("button", { name: "Create view" }).click();
  await expect(second.getByTestId("view-error")).toHaveAttribute(
    "data-code",
    "view_name_taken",
  );
  await expect(second.getByTestId("view-error")).toContainText(
    "already exists",
  );
  await second.getByLabel("View name", { exact: true }).fill("vpn");
  await second
    .getByLabel("Client prefixes", { exact: true })
    .fill("10.20.0.0/16");
  await second.getByRole("button", { name: "Create view" }).click();
  await expect(page.getByTestId("view-row-vpn")).toContainText("10.20.0.0/16");

  // previewZoneView. Only active views are selected, so while both views are staged every
  // address is served by the default; the named-view result is checked after activation below.
  const preview = (address: string) =>
    page.getByLabel("Client address", { exact: true }).fill(address);
  const runPreview = () =>
    page.getByRole("button", { name: "Preview", exact: true }).click();
  await preview("192.168.10.7");
  await runPreview();
  await expect(page.getByTestId("preview-view")).toHaveText(/^default/);
  await expect(page.getByTestId("preview-cidr")).toContainText("none");
  await expect(page.getByTestId("preview-acl")).toContainText(
    /allowed|refused/,
  );
  await preview("not-an-ip");
  await runPreview();
  await expect(page.getByTestId("view-error")).toContainText(
    "not an IP address",
  );

  // getZoneView + updateZoneView: the edit dialog loads the view fresh. Another writer changes
  // it behind the open dialog, so the save is refused with a reload prompt.
  const listed = (await (
    await page.request.get(`/api/v1/zones/${zoneId}/views`)
  ).json()) as {
    items: { id: string; name: string; revision: number }[];
  };
  const ext = listed.items.find((v) => v.name === "internal")!;
  await page.getByRole("button", { name: "Edit internal" }).click();
  const edit = page.getByRole("dialog", { name: "Edit view internal" });
  await expect(edit.getByLabel("Client prefixes", { exact: true })).toHaveValue(
    /192\.168\.10\.0\/24/,
  );
  const bump = await page.request.patch(
    `/api/v1/zones/${zoneId}/views/${ext.id}`,
    {
      data: {
        revision: ext.revision,
        cidrs: ["192.168.10.0/24", "fd20::/48", "192.168.11.0/24"],
      },
    },
  );
  expect(bump.status()).toBe(200);
  await edit
    .getByLabel("Client prefixes", { exact: true })
    .fill("192.168.10.0/24\nfd20::/48\n172.16.0.0/12");
  await edit.getByRole("button", { name: "Save view" }).click();
  await expect(edit.getByTestId("view-error")).toContainText(
    "changed by someone else",
  );
  await edit.getByRole("button", { name: "Reload" }).click();
  await expect(edit.getByLabel("Client prefixes", { exact: true })).toHaveValue(
    /192\.168\.11\.0\/24/,
  );
  await edit
    .getByLabel("Client prefixes", { exact: true })
    .fill("192.168.10.0/24\nfd20::/48\n192.168.11.0/24\n172.16.0.0/12");
  await edit.getByRole("button", { name: "Save view" }).click();
  await expect(edit).toHaveCount(0);
  await expect(page.getByTestId("view-row-internal")).toContainText(
    "172.16.0.0/12",
  );

  // listZoneTransferKeys, bindZoneTransferKey, unbindZoneTransferKey.
  const bindings = page.getByRole("region", { name: "Transfer key bindings" });
  await expect(
    bindings.getByRole("table", { name: "Bound transfer keys" }),
  ).toBeVisible();
  await bindings.getByLabel("View", { exact: true }).click();
  await page.getByRole("option", { name: "internal", exact: true }).click();
  await bindings.getByLabel("TSIG key", { exact: true }).click();
  await page.getByRole("option", { name: keyName, exact: true }).click();
  await bindings.getByRole("button", { name: "Bind key" }).click();
  const unbind = bindings.getByRole("button", {
    name: `Unbind ${keyName} from internal`,
  });
  await expect(unbind).toBeVisible();
  await unbind.click();
  await expect(unbind).toHaveCount(0);

  // setZoneEngineGroup: confirmed first. No view is active yet, so the capability gate is not needed.
  await page.getByTestId("view-engine-group").click();
  await page.getByRole("option", { name: groupName, exact: true }).click();
  await page.getByRole("button", { name: "Change engine group" }).click();
  const move = page.getByRole("dialog", { name: "Change engine group" });
  await expect(move).toContainText(groupName);
  await move.getByTestId("confirm-engine-group").click();
  await expect(move).toHaveCount(0);
  await expect(page.getByTestId("view-engine-group")).toContainText(groupName);

  // activateZoneView, first refused: a split zone needs explicit transfer peers and a TSIG key.
  // The server answers 400 split_settings and the dialog says what to set.
  const activateResponse = () =>
    page.waitForResponse(
      (r) =>
        r.request().method() === "POST" &&
        /\/views\/[^/]+\/activate$/.test(new URL(r.url()).pathname),
    );
  await page.getByRole("button", { name: "Activate internal" }).click();
  const act = page.getByRole("dialog", { name: "Activate view internal" });
  await expect(act.getByTestId("view-exposure-notice")).toContainText(
    "shared by clients of different views",
  );
  const refused = activateResponse();
  await act.getByTestId("confirm-activate").click();
  expect((await refused).status()).toBe(400);
  await expect(act.getByTestId("view-error")).toHaveAttribute(
    "data-code",
    "split_settings",
  );
  await expect(act.getByTestId("view-error")).toContainText("Transfers tab");
  await act.getByRole("button", { name: "Cancel" }).click();

  // Give the default and the view explicit transfer peers and the TSIG key (the Transfers tab's
  // fields, set through the API here), then activate for real.
  const allKeys = (await (
    await page.request.get("/api/v1/tsig-keys")
  ).json()) as {
    id: string;
    name: string;
  }[];
  const keyId = allKeys.find((k) => k.name === keyName)!.id;
  for (const id of [zoneId, ext.id]) {
    const z = await (await page.request.get(`/api/v1/zones/${id}`)).json();
    const r = await page.request.patch(`/api/v1/zones/${id}`, {
      data: {
        revision: z.revision,
        transfer: { allow_cidrs: ["192.0.2.0/24"], tsig_key_id: keyId },
      },
    });
    expect(r.status()).toBe(200);
  }
  await page.reload();
  await page.getByRole("tab", { name: "Views" }).click();
  await page.getByRole("button", { name: "Activate internal" }).click();
  const act2 = page.getByRole("dialog", { name: "Activate view internal" });
  const activated = activateResponse();
  await act2.getByTestId("confirm-activate").click();
  // 200 is the expected outcome. A 409 split_dns_incompatible is accepted too: it means an engine
  // of the e2e fleet lacks the split capability, and then the blockers must be listed.
  const status = (await activated).status();
  expect([200, 409]).toContain(status);
  if (status === 200) {
    await expect(page.getByTestId("view-state-internal")).toContainText(
      "active",
    );
    // The active view now selects its clients; the longest prefix wins and the rest get the default.
    await preview("192.168.10.7");
    await runPreview();
    await expect(page.getByTestId("preview-view")).toContainText("internal");
    await expect(page.getByTestId("preview-cidr")).toHaveText(
      "192.168.10.0/24",
    );
    await preview("203.0.113.9");
    await runPreview();
    await expect(page.getByTestId("preview-view")).toHaveText(/^default/);
  } else {
    await expect(act2.getByTestId("view-error")).toHaveAttribute(
      "data-code",
      "split_dns_incompatible",
    );
    await expect(
      act2.getByRole("table", { name: "Split DNS blockers" }),
    ).toBeVisible();
    await act2.getByRole("button", { name: "Cancel" }).click();
  }

  // getZoneFamilyDs + getZoneDnssecTrust + acknowledgeZoneExternalParent. No hosted parent exists
  // for this test zone, so its parent is external and the acknowledgement is always available.
  await page.getByRole("tab", { name: "DNSSEC" }).click();
  const trust = page.getByTestId("family-trust");
  await expect(trust.getByTestId("trust-parent-kind")).toHaveText("external");
  await expect(page.getByTestId("family-ds")).toBeVisible();
  await trust
    .getByRole("button", { name: "Acknowledge external parent" })
    .click();
  await page.getByTestId("confirm-acknowledge").click();
  await expect(trust).toContainText("Acknowledged by");
  await expect(
    trust.getByRole("button", { name: "Acknowledge external parent" }),
  ).toHaveCount(0);

  // The default view signs with ECDSA; a view asking for RSA is refused, naming the conflict.
  await page.getByRole("button", { name: "Enable signing" }).click();
  await expect(page.getByRole("table", { name: "Signing keys" })).toContainText(
    "ksk",
  );
  await expect(page.getByTestId("family-ds-count")).toContainText(
    /\d+ \(limit before warning: \d+\)/,
  );
  await expect(page.getByTestId("family-ds-warning")).toHaveCount(0);
  await page.getByRole("tab", { name: "Views" }).click();
  await page
    .getByTestId("view-row-vpn")
    .getByRole("link", { name: "vpn" })
    .click();
  await expect(page.getByTestId("zone-view-badge")).toContainText("view vpn");
  await expect(page.getByRole("button", { name: "Delete zone" })).toHaveCount(
    0,
  );
  await expect(page.getByRole("tab", { name: "Views" })).toHaveCount(0);
  await page.getByRole("tab", { name: "DNSSEC" }).click();
  await page.getByLabel("Algorithm", { exact: true }).click();
  await page.getByRole("option", { name: /RSA SHA-256/ }).click();
  await page.getByRole("button", { name: "Enable signing" }).click();
  const mismatch = page.getByTestId("view-error");
  await expect(mismatch).toHaveAttribute(
    "data-code",
    "dnssec_algorithm_mismatch",
  );
  await expect(page.getByTestId("algorithm-conflicts")).toContainText(
    "default view",
  );

  // deleteZoneView, then the zones table counts the remaining view.
  await page.getByRole("link", { name: "Default view and all views" }).click();
  await page.getByRole("tab", { name: "Views" }).click();
  await page.getByRole("button", { name: "Delete vpn" }).click();
  const delView = page.getByRole("dialog", { name: "Delete view vpn" });
  await expect(delView).toContainText("next view that matches");
  await delView.getByTestId("confirm-delete").click();
  await expect(page.getByTestId("view-row-vpn")).toHaveCount(0);
  await page.getByTestId("nav-zones").click();
  await expect(page.getByTestId(`zone-view-count-${zone}`)).toHaveText("1");

  // deleteZone: a default with views asks to cascade, listing the views.
  await page.getByRole("link", { name: zone }).click();
  await page.getByRole("button", { name: "Delete zone" }).click();
  const cascade = page.getByRole("dialog", { name: "Delete zone" });
  await expect(cascade.getByTestId("cascade-views")).toContainText("internal");
  await cascade.getByTestId("confirm-delete").click();
  await expect(page).toHaveURL(/\/zones$/);
  await expect(page.getByRole("link", { name: zone })).toHaveCount(0);
});

test("a viewer sees the views and the DNSSEC state read-only", async ({
  page,
}) => {
  await login(
    page,
    env("NEXORA_E2E_ADMIN_USER"),
    env("NEXORA_E2E_ADMIN_PASSWORD"),
  );
  const zone = `views-ro-${Date.now()}.test.`;
  const zoneId = await seedZone(page, zone);
  await seedView(page, zoneId, "internal", ["192.168.10.0/24"]);
  await logout(page);

  await login(
    page,
    env("NEXORA_E2E_VIEWER_USER"),
    env("NEXORA_E2E_VIEWER_PASSWORD"),
  );
  await page.goto(`/zones/${zoneId}`);
  await expect(page.getByRole("heading", { name: zone })).toBeVisible();
  await expect(page.getByRole("button", { name: "Delete zone" })).toHaveCount(
    0,
  );
  await page.getByRole("tab", { name: "Views" }).click();
  await expect(page.getByTestId("view-row-internal")).toContainText(
    "192.168.10.0/24",
  );
  await expect(
    page.getByText("Operators and administrators can change views."),
  ).toBeVisible();
  for (const name of [
    "New view",
    "Edit internal",
    "Activate internal",
    "Delete internal",
    "Bind key",
    "Change engine group",
  ])
    await expect(page.getByRole("button", { name })).toHaveCount(0);
  // Preview only reads, so a viewer can use it.
  await page.getByLabel("Client address", { exact: true }).fill("192.168.10.9");
  await page.getByRole("button", { name: "Preview", exact: true }).click();
  await expect(page.getByTestId("preview-view")).toHaveText(/^default/);
  await page.getByRole("tab", { name: "DNSSEC" }).click();
  await expect(page.getByTestId("family-trust")).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Acknowledge external parent" }),
  ).toHaveCount(0);

  // Clean up as the admin again.
  const back = await page.request.post("/api/v1/auth/login", {
    data: {
      username: env("NEXORA_E2E_ADMIN_USER"),
      password: env("NEXORA_E2E_ADMIN_PASSWORD"),
    },
  });
  expect(back.status()).toBe(200);
  await dropZone(page, zoneId);
});

test("structured refusals and the DS warning render as tables", async ({
  page,
}) => {
  // The server's 409 bodies are replayed here, because the e2e fleet cannot be made to produce an
  // incompatible engine or a blocking trust cell on demand. This checks only what the GUI shows.
  await login(
    page,
    env("NEXORA_E2E_ADMIN_USER"),
    env("NEXORA_E2E_ADMIN_PASSWORD"),
  );
  const zone = `views-409-${Date.now()}.test.`;
  const zoneId = await seedZone(page, zone);
  await seedView(page, zoneId, "internal", ["192.168.10.0/24"]);
  await page.goto(`/zones/${zoneId}`);
  await page.getByRole("tab", { name: "Views" }).click();

  await page.route("**/api/v1/zones/*/views/*/activate", (route) =>
    route.fulfill({
      status: 409,
      contentType: "application/json",
      json: {
        code: "split_dns_incompatible",
        message: "1 engine or management instance(s) cannot serve split DNS",
        blockers: [
          {
            kind: "engine",
            id: "e1",
            name: "old-engine",
            missing: ["split_dns_views"],
          },
        ],
      },
    }),
  );
  await page.getByRole("button", { name: "Activate internal" }).click();
  const act = page.getByRole("dialog", { name: "Activate view internal" });
  await act.getByTestId("confirm-activate").click();
  const blockers = act.getByRole("table", { name: "Split DNS blockers" });
  await expect(blockers).toContainText("engine");
  await expect(blockers).toContainText("old-engine");
  await expect(blockers).toContainText("split_dns_views");

  const cell = {
    parent_family_id: zoneId,
    child_family_id: zoneId,
    parent_name: "example.com.",
    child_name: zone,
    parent_view_id: zoneId,
    child_view_id: zoneId,
    parent_view: "default",
    child_view: "internal",
    class: "missing_ds",
    reason: "the parent view has no DS for the signed child",
    example_cidrs: ["192.168.10.0/24"],
    cidr_count: 1,
  };
  await page.unroute("**/api/v1/zones/*/views/*/activate");
  await page.route("**/api/v1/zones/*/views/*/activate", (route) =>
    route.fulfill({
      status: 409,
      contentType: "application/json",
      json: {
        code: "dnssec_trust",
        message:
          "activating the view would break DNSSEC validation for some clients",
        cells: [cell],
      },
    }),
  );
  await act.getByTestId("confirm-activate").click();
  await expect(act.getByTestId("view-error")).toContainText(
    "break DNSSEC validation",
  );
  const cells = act.getByRole("table", { name: "Blocking trust cells" });
  await expect(cells).toContainText("missing ds");
  await expect(cells.getByRole("row", { name: /missing ds/ })).toHaveAttribute(
    "data-blocking",
    "true",
  );
  await act.getByRole("button", { name: "Cancel" }).click();

  // The family panel: the DS count warning with its threshold, and a highlighted blocking cell.
  await page.route("**/api/v1/zones/*/dnssec/family-ds", async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    await route.fulfill({
      response: res,
      json: {
        ...body,
        count: 9,
        count_with_retiring: 9,
        threshold: 8,
        warn: true,
      },
    });
  });
  await page.route("**/api/v1/zones/*/dnssec/trust", async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    await route.fulfill({
      response: res,
      json: {
        ...body,
        status: "inconsistent",
        cells: [cell],
        blocking: [cell],
      },
    });
  });
  await page.getByRole("tab", { name: "DNSSEC" }).click();
  await expect(page.getByTestId("family-ds-warning")).toContainText(
    "9 DS records at the parent; some registrars limit this",
  );
  await expect(page.getByTestId("family-ds-warning")).toContainText("8");
  await expect(page.getByTestId("trust-blocking")).toContainText(
    "must be fixed",
  );
  await expect(
    page
      .getByRole("table", { name: "DNSSEC trust cells" })
      .getByTestId("trust-class-missing_ds"),
  ).toBeVisible();

  await page.unrouteAll({ behavior: "ignoreErrors" });
  await dropZone(page, zoneId);
});
