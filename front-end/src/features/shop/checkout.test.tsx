// @vitest-environment jsdom
import type { CheckoutMethodView, OrderView } from "@shah-kelid/contracts";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { Provider } from "react-redux";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import { accountApi } from "@/api/account";
import { shopApi } from "@/api/shop";
import "@/lib/i18n";
import { createTestStore } from "@/testing/test-store";

import { Checkout } from "./components/checkout";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const plan = { id: "p", name: "Plan", slug: "p", description: "", priceToman: 125, durationDays: 30, deviceLimit: null, dataLimitBytes: null };
const order: OrderView = {
  id: "existing", number: 1, plan, kind: "new", status: "pending", totalToman: 125,
  subscription: null, payment: null, invoiceNumber: null, createdAt: "", expiresAt: "", paidAt: null,
};
const host = document.createElement("div");
let root: ReturnType<typeof createRoot> | undefined;
afterEach(async () => {
  await act(async () => root?.unmount());
  root = undefined;
  vi.unstubAllGlobals();
});

async function render(methods: CheckoutMethodView[], free = false) {
  const requests: string[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo, init?: RequestInit) => {
    const req = new Request(input, init);
    const path = new URL(req.url).pathname;
    requests.push(path);
    return Response.json(path.endsWith("/payment-methods") ? methods : order);
  });
  root = createRoot(host);
  const store = createTestStore();
  await act(async () => {
    root!.render(
      <Provider store={store}>
        <MemoryRouter>
          {free ? <Checkout plan={{ ...plan, priceToman: 0 }} /> : <Checkout plan={plan} existingOrder={order} />}
        </MemoryRouter>
      </Provider>,
    );
  });
  await act(async () => {
    await Promise.all(store.dispatch(shopApi.util.getRunningQueriesThunk()));
    await new Promise((resolve) => setTimeout(resolve, 30));
  });
  return requests;
}

it("offers only configured payment methods and retries on the same order", async () => {
  const requests = await render([{ method: "usdt_tron", rateTomanPerUsdt: 100000 }]);
  expect([...host.querySelectorAll("input")].map((el) => el.value)).toEqual(["usdt_tron"]);
  await act(async () => host.querySelector("button")!.click());
  expect(requests).toContain("/api/v1/shop/orders/existing/pay/usdt");
  expect(requests).not.toContain("/api/v1/shop/orders");
});

it("disables paid checkout without methods and never falls back to an unconfigured gateway", async () => {
  await render([]);
  expect(host.querySelector("button")?.disabled).toBe(true);
});

it("allows free plans without asking for a payment method", async () => {
  const requests = await render([], true);
  expect(host.querySelector("button")?.disabled).toBe(false);
  expect(requests).toEqual([]);
});

it("drops cached customer orders when signing out", async () => {
  const store = createTestStore();
  await store.dispatch(shopApi.util.upsertQueryData("shopOrders", undefined, [order]));
  const cached = () => shopApi.endpoints.shopOrders.select()(store.getState()).data;
  expect(cached()?.[0]?.id).toBe(order.id);
  vi.stubGlobal("fetch", async () => new Response(null, { status: 204 }));
  await store.dispatch(accountApi.endpoints.accountSignOut.initiate()).unwrap();
  await vi.waitFor(() => expect(cached()).toBeUndefined());
});
