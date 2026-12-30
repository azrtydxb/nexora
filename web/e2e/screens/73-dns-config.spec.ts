import { test, expect, env, login } from "../fixtures";

// getDnsConfig and applyDnsConfig have no screen: another system calls them. The page requests them
// with the session of a signed-in operator, as TestGUICoverage counts browser requests only. The dry
// run and the unchanged document leave the settings of the other specs alone.
test("the DNS settings document is read, checked and applied", async ({
  page,
}) => {
  await login(
    page,
    env("NEXORA_E2E_ADMIN_USER"),
    env("NEXORA_E2E_ADMIN_PASSWORD"),
  );
  const out = await page.evaluate(async () => {
    const url = "/api/v1/dns-config";
    const put = async (body: unknown) => {
      const res = await fetch(url, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      return { status: res.status, body: await res.json() };
    };
    const state = await (await fetch(url)).json();
    const dry = await put({
      config: { allowlist: [...state.config.allowlist, "dry-run.example"] },
      dry_run: true,
    });
    const same = await put({ config: state.config, if_digest: state.digest });
    const stale = await put({ config: {}, if_digest: "0".repeat(64) });
    return { state, dry, same, stale };
  });
  expect(out.dry.status).toBe(200);
  expect(out.dry.body.applied).toBe(false);
  expect(out.dry.body.changes).toEqual([
    { section: "allowlist", action: "updated", name: "" },
  ]);
  expect(out.same.status).toBe(200);
  expect(out.same.body).toMatchObject({
    applied: false,
    digest: out.state.digest,
    changes: [],
  });
  expect(out.stale.status).toBe(409);
  expect(out.stale.body.code).toBe("config_changed");
});
