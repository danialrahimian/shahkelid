import type { OrderView } from "@shah-kelid/contracts";
import { describe, expect, it } from "vitest";

import { pollEvery, stageOf } from "./order-stage";

/**
 * What the buyer is told on the order page, and how often it looks again.
 * The page must never say "failed" for money that arrived, nor stop
 * looking while the service is still being made.
 */

const anOrder = (overrides: Partial<OrderView> = {}): OrderView => ({
  id: "o",
  number: 100001,
  kind: "new",
  status: "pending",
  totalToman: 150000,
  plan: { id: "p", slug: "m", name: "ماهانه", description: "", dataLimitBytes: null, durationDays: 30, deviceLimit: null, priceToman: 150000 },
  createdAt: "2026-09-30T00:00:00Z",
  expiresAt: "2026-09-30T01:00:00Z",
  paidAt: null,
  payment: null,
  subscription: null,
  invoiceNumber: null,
  ...overrides,
});

const payment = (status: NonNullable<OrderView["payment"]>["status"]) => ({
  method: "zarinpal" as const,
  status,
  refId: null,
  failureReason: null,
  crypto: null,
});

describe("The order page", () => {
  it("Stops polling when a previously delivered service was deleted or refunded", () => {
    const subscription = { id: "s", status: "deleted" as const, link: null };
    for (const kind of ["new", "renewal"] as const) {
      expect(stageOf(anOrder({ kind, status: "fulfilled", subscription }))).toBe("deleted");
      expect(stageOf(anOrder({ kind, status: "refunded", subscription }))).toBe("refunded");
    }
    expect(pollEvery("deleted")).toBe(0);
    expect(pollEvery("refunded")).toBe(0);
    expect(stageOf(anOrder({ status: "failed" }))).toBe("failed");
  });

  it("When the link exists, then the service is ready and the page stops asking", () => {
    const order = anOrder({
      status: "fulfilled",
      payment: payment("succeeded"),
      subscription: { id: "s", status: "on_hold", link: "https://x/s/abc" },
    });
    expect(stageOf(order)).toBe("ready");
    expect(pollEvery(stageOf(order))).toBe(0);
  });

  it("When paid but the service is not on the panel yet, then it is being prepared and asked about every 2 s", () => {
    const order = anOrder({ status: "fulfilled", payment: payment("succeeded"), subscription: { id: "s", status: "provisioning", link: null } });
    expect(stageOf(order)).toBe("preparing");
    expect(pollEvery("preparing")).toBe(2000);
  });

  it("When paid but no server had room (no subscription yet), then it says the service is delayed, not failed", () => {
    expect(stageOf(anOrder({ status: "paid", payment: payment("succeeded") }))).toBe("delayed");
    expect(pollEvery("delayed")).toBe(15000);
  });

  it("When the panel turned the service down and the retries ran out, then it says delayed instead of spinning for ever", () => {
    const order = anOrder({
      status: "fulfilled",
      payment: payment("succeeded"),
      subscription: { id: "s", status: "provisioning_failed", link: null },
    });
    expect(stageOf(order)).toBe("delayed");
  });

  it("When staff then make the service, then the delayed order turns ready on its own", () => {
    const order = anOrder({
      status: "fulfilled",
      payment: payment("succeeded"),
      subscription: { id: "s", status: "on_hold", link: "https://x/s/abc" },
    });
    expect(stageOf(order)).toBe("ready");
  });

  it("When a pending order's payment is in each state, then the page says the matching thing", () => {
    const expected = {
      initiated: "checking",
      pending: "checking",
      pending_review: "review",
      failed: "failed",
      expired: "failed",
    } as const;
    for (const [status, stage] of Object.entries(expected)) {
      expect(stageOf(anOrder({ payment: payment(status as keyof typeof expected) })), status).toBe(stage);
    }
    expect(stageOf(anOrder())).toBe("waiting_payment");
  });

  it("When an order is cancelled, then it reads as closed, with no way to pay", () => {
    expect(stageOf(anOrder({ status: "cancelled" }))).toBe("expired");
  });

  it("When the payment is still being checked, then the page keeps asking", () => {
    expect(stageOf(anOrder({ payment: payment("pending") }))).toBe("checking");
  });

  it("When a receipt is under review, then it says so and asks less often", () => {
    expect(stageOf(anOrder({ payment: { ...payment("pending_review"), method: "card_transfer" } }))).toBe("review");
    expect(pollEvery("review")).toBe(15000);
  });

  it("When the payment failed, then it says so and stops asking", () => {
    expect(stageOf(anOrder({ payment: payment("failed") }))).toBe("failed");
    expect(pollEvery("failed")).toBe(0);
  });

  it("When a USDT quote is waiting, then the page shows what to send and keeps watching", () => {
    const order = anOrder({
      payment: {
        ...payment("pending"),
        method: "usdt_tron",
        crypto: {
          asset: "USDT",
          network: "TRON",
          address: "TGBCcHD7f7eeVpzpy6rE9FcgAgg4CWugVT",
          amount: "1.500347",
          amountUnits: 1500347,
          rateTomanPerUsdt: 100000,
          expiresAt: "2026-09-30T01:00:00Z",
        },
      },
    });
    expect(stageOf(order)).toBe("awaiting_transfer");
    expect(pollEvery("awaiting_transfer")).toBe(5000);
  });

  it("When a renewal is paid, then it is being prepared until the panel has it, though the link already exists", () => {
    const renewal = anOrder({
      kind: "renewal",
      status: "paid",
      payment: payment("succeeded"),
      subscription: { id: "s", status: "active", link: "https://x/s/abc" },
    });
    expect(stageOf(renewal)).toBe("preparing");
    expect(stageOf({ ...renewal, status: "fulfilled" })).toBe("renewed");
    expect(pollEvery("renewed")).toBe(0);
  });

  it("When the order lapsed unpaid, then it is expired", () => {
    expect(stageOf(anOrder({ status: "expired", payment: payment("expired") }))).toBe("expired");
  });
});
