import assert from "node:assert/strict";
import { describe, it } from "node:test";

import { PasarGuardDriver } from "../src/modules/provisioning/pasarguard";

/**
 * The PasarGuard driver signed in with a reseller's account (PasarGuard's
 * "operator" role): it may read groups' ids and names only, and the panel
 * may have switched some subscription formats off. Answers stand in for the
 * panel's, as PasarGuard v5.6 gives them.
 */

const BASE = "https://panel.test";

const panel = (routes: Record<string, (init: RequestInit | undefined) => Response>) => {
  const asked: string[] = [];
  const fetchImpl = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    asked.push(url.replace(BASE, ""));
    const route = routes[url.replace(BASE, "")];
    return route ? route(init) : new Response("not found", { status: 404 });
  }) as typeof fetch;
  return { driver: new PasarGuardDriver(BASE, { kind: "api_key", apiKey: "k" }, fetchImpl), asked };
};

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

describe("PasarGuard with a reseller's account", () => {
  it("When the full group list is forbidden, then the simple one is read: ids and names", async () => {
    const { driver } = panel({
      "/api/groups": () => json({ detail: "Permission denied: groups.read" }, 403),
      "/api/groups/simple": () => json({ groups: [{ id: 2, name: "de" }, { id: 7, name: "nl" }], total: 2 }),
    });

    assert.deepEqual(await driver.listGroups(), [
      { id: 2, name: "de" },
      { id: 7, name: "nl" },
    ]);
  });

  it("When an owner's account reads them, then the groups come with their inbounds", async () => {
    const { driver, asked } = panel({
      "/api/groups": () => json({ groups: [{ id: 2, name: "de", inbound_tags: ["vless-ws"] }], total: 1 }),
    });

    assert.deepEqual(await driver.listGroups(), [{ id: 2, name: "de", inboundTags: ["vless-ws"] }]);
    assert.ok(!asked.includes("/api/groups/simple"));
  });

  it("When the plain list of links is switched off, then the base64 one is read and decoded", async () => {
    const links = "vless://u@a.example.com:443?type=ws#DE\ntrojan://p@b.example.com:443?type=grpc#NL";
    const { driver, asked } = panel({
      "/sub/abc/links": () => json({ detail: "Client not supported" }, 406),
      "/sub/abc/links_base64": () => new Response(Buffer.from(links).toString("base64")),
    });

    assert.equal(await driver.readLinks(`${BASE}/sub/abc`), links);
    assert.deepEqual(asked, ["/sub/abc/links", "/sub/abc/links_base64"]);
  });

  it("When both are switched off, then it is read as a links app reads it", async () => {
    const { driver } = panel({
      "/sub/abc/links": () => json({}, 406),
      "/sub/abc/links_base64": () => json({}, 406),
      "/sub/abc": (init) =>
        new Headers(init?.headers).get("user-agent")?.startsWith("v2rayNG")
          ? new Response(Buffer.from("vless://u@a:443#DE").toString("base64"))
          : new Response("<html>", { status: 200 }),
    });

    assert.equal(await driver.readLinks(`${BASE}/sub/abc/`), "vless://u@a:443#DE");
  });

  it("When the link gives nothing readable, then it is an error, not an empty group", async () => {
    const { driver } = panel({
      "/sub/abc/links": () => json({}, 406),
      "/sub/abc/links_base64": () => json({}, 406),
      "/sub/abc": () => new Response("<html>", { status: 200 }),
    });

    await assert.rejects(driver.readLinks(`${BASE}/sub/abc`));
  });

  it("When the shop reads a group's hosts, then the Xray JSON is read (it carries every host), else the links", async () => {
    const xray = JSON.stringify([{ remarks: "XH", outbounds: [{ protocol: "vless", streamSettings: { network: "xhttp" } }] }]);
    const withXray = panel({ "/sub/abc/xray": () => new Response(xray, { headers: { "content-type": "application/json" } }) });
    assert.equal(await withXray.driver.readConfigs(`${BASE}/sub/abc`), xray);

    const off = panel({
      "/sub/abc/xray": () => json({ detail: "Client not supported" }, 406),
      "/sub/abc/links": () => new Response("vless://u@a:443#DE"),
    });
    assert.equal(await off.driver.readConfigs(`${BASE}/sub/abc/`), "vless://u@a:443#DE");
    assert.deepEqual(off.asked, ["/sub/abc/xray", "/sub/abc/links"]);
  });
});

describe("PasarGuard subscription refresh", () => {
  it("requests URLs explicitly, including for a reseller without system.read", async () => {
    const { driver } = panel({
      "/api/system": () => json({}, 403),
      "/api/users?offset=0&limit=1&load_sub=true&sort=username": () =>
        json({ users: [{ id: 7, username: "sk_test", status: "active", subscription_url: "/sub/new" }], total: 1 }),
    });
    assert.deepEqual(await driver.health(), { version: null });
    const page = await driver.listUsers({ offset: 0, limit: 1 });
    assert.equal(page.users[0]?.subscriptionUrl, `${BASE}/sub/new`);
  });

  it("never treats a missing link or the dashboard as a subscription", async () => {
    for (const subscription_url of ["", null, undefined, "/", BASE, "file:///sub/x"]) {
      const { driver } = panel({ "/api/user/by-username/u": () => json({ subscription_url }) });
      await assert.rejects(driver.getUser("u"), /invalid subscription URL/);
    }
  });

  it("keeps signed parameters and rejects broken JSON and HTML containing URLs", async () => {
    const { driver } = panel({
      "/sub/token/xray?key=a%2Bb": () => new Response("[{"),
      "/sub/token/links?key=a%2Bb": () => new Response('<html><a href="https://example.org">home</a></html>'),
      "/sub/token/links_base64?key=a%2Bb": () => new Response(Buffer.from("vless://u@a:443#One").toString("base64")),
    });
    assert.equal(await driver.readConfigs(`${BASE}/sub/token/?key=a%2Bb`), "vless://u@a:443#One");
  });

  it("stops on HWID rejection", async () => {
    const { driver, asked } = panel({ "/sub/token/links": () => json({}, 403) });
    await assert.rejects(driver.readLinks(`${BASE}/sub/token`), /HTTP 403/);
    assert.deepEqual(asked, ["/sub/token/links"]);
  });
});
