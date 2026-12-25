import type { InvoiceView, OrderView, PublicPlan } from "@shah-kelid/contracts";
import { and, asc, desc, eq, exists, inArray, isNull, lt, ne, or, sql } from "drizzle-orm";

import config from "../../config";
import type { Db, Executor } from "../../platform/db/client";
import { ApiError, notFound } from "../../platform/http/api-error";
import { planGroups, plans } from "../catalog/schema";
import { groupSources } from "../groups/schema";
import { groupIdsOfPlan } from "../groups/service";
import { accountLabel, users } from "../identity/schema";
import { post } from "../ledger/ledger";
import { alertStaff } from "../notifications/alerts";
import { format, notifyCustomer, siteUrl } from "../notifications/notify";
import { panels } from "../infrastructure/schema";
import { subscriptions } from "../subscriptions/schema";
import { assertRenewable, requestRenewal, type Snapshot } from "../subscriptions/renewal";
import { createSubscription, linkFor } from "../subscriptions/service";
import { quoteForPayment } from "./crypto-quote";
import { invoices, orderItems, orders, payments } from "./schema";

/**
 * Orders: what a customer is buying, and everything that happens once it is
 * paid for.
 *
 * The one rule this module exists to keep: **once money is confirmed, it is
 * recorded, whatever else fails.** Settling a payment is a single
 * transaction (the payment, the ledger, the order, the invoice), and making
 * the subscription is tried inside it on its own savepoint. No room on any
 * server, a plan gone off sale: the subscription waits, staff are told, and
 * the money is still on the books.
 */

export type OrderRow = typeof orders.$inferSelect;
export type PaymentRow = typeof payments.$inferSelect;
type PlanRow = typeof plans.$inferSelect;

/** How a payment method reads in a customer's email. */
const METHOD_NAMES: Record<string, string> = {
  zarinpal: "زرین‌پال",
  card_transfer: "کارت‌به‌کارت",
  usdt_tron: "تتر (ترون)",
  nowpayments: "ارز دیجیتال",
  wallet: "کیف پول",
};

const GATEWAY_ACCOUNT = {
  zarinpal: "gateway_zarinpal",
  card_transfer: "gateway_card",
  nowpayments: "gateway_nowpayments",
  usdt_tron: "gateway_usdt_tron",
} as const;

// ------------------------------------------------------------------ plans

export const toPublicPlan = (plan: PlanRow | PublicPlan): PublicPlan => ({
  id: plan.id,
  slug: plan.slug,
  name: plan.name,
  description: plan.description,
  dataLimitBytes: plan.dataLimitBytes,
  durationDays: plan.durationDays,
  deviceLimit: plan.deviceLimit,
  priceToman: plan.priceToman,
});

/** Plans on sale: active, public, not archived, not the trial, and sold on at least one panel. */
const onSale = and(
  eq(plans.isActive, true),
  eq(plans.isPublic, true),
  eq(plans.isTrial, false),
  isNull(plans.archivedAt),
  exists(
    sql`(select 1 from ${planGroups} pg
      join ${groupSources} gs on gs.group_id = pg.group_id
      join ${panels} p on p.id = gs.panel_id and p.is_active
      where pg.plan_id = ${plans.id})`,
  ),
);

export const plansOnSale = async (db: Db) =>
  (await db.select().from(plans).where(onSale).orderBy(asc(plans.sortOrder), asc(plans.priceToman))).map(
    toPublicPlan,
  );

// ----------------------------------------------------------------- reading

const orderOf = async (executor: Executor, userId: string, orderId: string) => {
  const [order] = await executor
    .select()
    .from(orders)
    .where(and(eq(orders.id, orderId), eq(orders.userId, userId)));
  if (!order) throw notFound("No such order");
  return order;
};

const snapshotOf = async (executor: Executor, orderId: string): Promise<Snapshot> => {
  const [item] = await executor.select().from(orderItems).where(eq(orderItems.orderId, orderId));
  return item!.planSnapshot as Snapshot;
};

export const orderView = async (executor: Executor, order: OrderRow): Promise<OrderView> => {
  const [payment] = await executor
    .select()
    .from(payments)
    .where(eq(payments.orderId, order.id))
    .orderBy(desc(sql`${payments.status} = 'succeeded'`), desc(payments.createdAt))
    .limit(1);

  let subscription: OrderView["subscription"] = null;
  if (order.subscriptionId) {
    const [row] = await executor
      .select({ subscription: subscriptions, subscriptionBaseUrl: panels.subscriptionBaseUrl })
      .from(subscriptions)
      .innerJoin(panels, eq(panels.id, subscriptions.panelId))
      .where(eq(subscriptions.id, order.subscriptionId));
    if (row) {
      const ready = !["provisioning", "provisioning_failed", "deleted"].includes(row.subscription.status);
      subscription = {
        id: row.subscription.id,
        status: row.subscription.status,
        link: ready ? linkFor(row.subscription.accessToken, row.subscriptionBaseUrl) : null,
      };
    }
  }

  const [invoice] = await executor
    .select({ number: invoices.number })
    .from(invoices)
    .where(eq(invoices.orderId, order.id));

  return {
    id: order.id,
    number: order.number,
    kind: order.kind === "renewal" ? "renewal" : "new",
    status: order.status,
    totalToman: order.totalToman,
    plan: toPublicPlan(await snapshotOf(executor, order.id)),
    createdAt: order.createdAt.toISOString(),
    expiresAt: order.expiresAt.toISOString(),
    paidAt: order.paidAt?.toISOString() ?? null,
    payment: payment
      ? {
          method: payment.method,
          status: payment.status,
          refId: payment.providerRefId,
          failureReason: payment.failureReason,
          crypto:
            payment.method === "usdt_tron" && payment.status === "pending"
              ? await quoteForPayment(executor, payment.id)
              : null,
        }
      : null,
    subscription,
    invoiceNumber: invoice?.number ?? null,
  };
};

export const myOrder = async (db: Db, userId: string, orderId: string) =>
  orderView(db, await orderOf(db, userId, orderId));

export const myOrders = async (db: Db, userId: string) => {
  const rows = await db
    .select()
    .from(orders)
    .where(eq(orders.userId, userId))
    .orderBy(desc(orders.createdAt))
    .limit(50);
  return Promise.all(rows.map((order) => orderView(db, order)));
};

// ---------------------------------------------------------------- ordering

/**
 * A new order for a plan. With an idempotency key, asking twice (a double
 * click, a retried request) returns the first order instead of a second.
 */
export const createOrder = async (
  db: Db,
  userId: string,
  planId: string,
  idempotencyKey?: string,
  renewSubscriptionId?: string,
): Promise<OrderView> => {
  if (idempotencyKey) {
    const [existing] = await db
      .select()
      .from(orders)
      .where(and(eq(orders.userId, userId), eq(orders.idempotencyKey, idempotencyKey)));
    if (existing) return orderView(db, existing);
  }

  try {
    const order = await db.transaction(async (tx) => {
      // savePlan updates the plan before replacing its groups. Read both
      // under the same row lock so a sale cannot mix two revisions.
      const [plan] = await tx.select().from(plans).where(and(eq(plans.id, planId), onSale)).for("share");
      if (!plan) throw new ApiError(404, "PLAN_NOT_ON_SALE", "That plan is not on sale");
      const groupIds = await groupIdsOfPlan(tx, plan.id);
      if (renewSubscriptionId) await assertRenewable(tx, userId, renewSubscriptionId, groupIds);
      const [order] = await tx
        .insert(orders)
        .values({
          userId,
          kind: renewSubscriptionId ? "renewal" : "new",
          subscriptionId: renewSubscriptionId ?? null,
          subtotalToman: plan.priceToman,
          totalToman: plan.priceToman,
          idempotencyKey: idempotencyKey ?? null,
          expiresAt: new Date(Date.now() + config.checkout.orderTtlMs),
        })
        .returning();
      await tx.insert(orderItems).values({
        orderId: order!.id,
        planId: plan.id,
        planSnapshot: { ...toPublicPlan(plan), trafficReset: plan.trafficReset, groupIds } satisfies Snapshot,
        unitPriceToman: plan.priceToman,
        totalToman: plan.priceToman,
      });
      // Nothing to pay: it is paid.
      if (plan.priceToman === 0) return markPaidAndFulfil(tx, order!, null);
      return order!;
    });
    return orderView(db, order);
  } catch (error) {
    // The same key sent twice at once: the second insert lost the race.
    const cause = (error as { cause?: { code?: string } }).cause ?? error;
    if (idempotencyKey && (cause as { code?: string }).code === "23505") {
      const [existing] = await db
        .select()
        .from(orders)
        .where(and(eq(orders.userId, userId), eq(orders.idempotencyKey, idempotencyKey)));
      if (existing) return orderView(db, existing);
    }
    throw error;
  }
};

/** An order that can still be paid: this customer's, pending, not lapsed. */
export const payableOrder = async (executor: Executor, userId: string, orderId: string) => {
  // Called inside the transaction inserting the attempt. A second submit
  // waits here, then sees a receipt committed by the first request.
  const [order] = await executor.select().from(orders)
    .where(and(eq(orders.id, orderId), eq(orders.userId, userId))).for("no key update");
  if (!order) throw notFound("No such order");
  const [waiting] = await executor.select({ id: payments.id }).from(payments)
    .where(and(eq(payments.orderId, order.id), eq(payments.status, "pending_review")));
  if (waiting) throw new ApiError(409, "ORDER_NOT_PAYABLE", "A receipt is already waiting for review");
  if (order.status !== "pending" || order.expiresAt.getTime() < Date.now()) {
    throw new ApiError(409, "ORDER_NOT_PAYABLE", `The order is ${order.status}`);
  }
  return order;
};

/** Reserve an attempt before contacting the gateway, without holding a lock during HTTP. */
export const beginGatewayPayment = (db: Db, userId: string, orderId: string, method: "zarinpal" | "nowpayments") =>
  db.transaction(async (tx) => {
    const order = await payableOrder(tx, userId, orderId);
    const [payment] = await tx.insert(payments)
      .values({ orderId: order.id, userId, method, amountToman: order.totalToman })
      .returning();
    return { order, payment: payment! };
  });

// ---------------------------------------------------------------- settling

/**
 * The order is paid: record it, issue the invoice, and make the
 * subscription. The subscription is tried on a savepoint, so its failure
 * cannot undo the rest.
 */
const markPaidAndFulfil = async (tx: Executor, order: OrderRow, paymentId: string | null) => {
  const [paid] = await tx
    .update(orders)
    .set({ status: "paid", paidAt: new Date() })
    .where(eq(orders.id, order.id))
    .returning();

  const plan = await snapshotOf(tx, order.id);
  const [customer] = await tx
    .select({ email: users.email, displayName: users.displayName })
    .from(users)
    .where(eq(users.id, order.userId));
  await tx.insert(invoices).values({
    orderId: order.id,
    userId: order.userId,
    subtotalToman: order.subtotalToman,
    discountToman: order.discountToman,
    totalToman: order.totalToman,
    lines: [{ description: plan.name, planId: plan.id, quantity: 1, unitPriceToman: order.totalToman }],
    customerSnapshot: customer ?? {},
  });

  return fulfil(tx, paid!, paymentId);
};

/** Makes a new order's subscription, on a savepoint; throws why not (NO_SERVER_AVAILABLE says which condition). */
const makeSubscriptionFor = async (tx: Executor, order: OrderRow) => {
  const plan = await snapshotOf(tx, order.id);
  const subscriptionId = await tx.transaction((savepoint) =>
    createSubscription(savepoint, "system", { userId: order.userId, planId: plan.id, orderId: order.id, snapshot: plan }),
  );
  const [fulfilled] = await tx
    .update(orders)
    .set({ status: "fulfilled", fulfilledAt: new Date(), subscriptionId })
    .where(eq(orders.id, order.id))
    .returning();
  return fulfilled!;
};

/** Makes the order's subscription, or leaves the order paid and tells staff why not. */
export const fulfil = async (tx: Executor, order: OrderRow, paymentId: string | null) => {
  if (order.kind === "renewal") {
    // Applied to the panel by the worker, which retries; the order stays
    // "paid" until the panel has it.
    await requestRenewal(tx, order);
    return order;
  }
  const plan = await snapshotOf(tx, order.id);
  try {
    return await makeSubscriptionFor(tx, order);
  } catch (error) {
    const reason = error instanceof ApiError ? `${error.code}: ${error.message}` : (error as Error).message;
    await alertStaff(
      tx,
      {
        subject: "Order paid, but its service was not made",
        text: [
          `Order ${order.number} (${plan.name}) is paid${paymentId ? ` (payment ${paymentId})` : ""}, but its subscription was not made.`,
          `Reason: ${reason}`,
          "Once that is fixed, open the customer's page in the staff area and press \"Make subscription\" on this order.",
        ].join("\n"),
      },
      { type: "order", id: order.id },
    );
    return order;
  }
};

/**
 * A payment is confirmed (by the gateway, or by staff for a card transfer).
 * Safe to call twice: the second call finds the payment settled and does
 * nothing, so a duplicate callback cannot make a second subscription.
 */
export const settlePayment = async (
  db: Executor,
  paymentId: string,
  confirmation: {
    refId?: string | null;
    payload?: Record<string, unknown>;
    reviewedByUserId?: string;
    /** Settle only if the payment is still in this state (a receipt still waiting for review). */
    onlyFrom?: PaymentRow["status"];
  },
) =>
  db.transaction(async (tx) => {
    const [payment] = await tx.select().from(payments).where(eq(payments.id, paymentId)).for("update");
    if (!payment) throw notFound("No such payment");
    if (payment.status === "succeeded") return { settled: false as const, reason: "already" };
    if (confirmation.onlyFrom && payment.status !== confirmation.onlyFrom) {
      return { settled: false as const, reason: "not_waiting" };
    }

    const [order] = await tx.select().from(orders).where(eq(orders.id, payment.orderId)).for("update");
    if (order!.status !== "pending" && order!.status !== "expired") {
      // Paid twice (two tabs, two methods), or paid for an order that was
      // cancelled or refunded: the money is real and must be returned.
      const paidAlready = order!.status === "paid" || order!.status === "fulfilled";
      await tx
        .update(payments)
        .set({
          status: "failed",
          failureReason: paidAlready ? "order_already_paid" : `order_${order!.status}`,
          providerRefId: confirmation.refId ?? null,
        })
        .where(eq(payments.id, paymentId));
      await alertStaff(
        tx,
        {
          subject: paidAlready ? "A second payment for one order" : "A payment for an order that is no longer open",
          text: [
            paidAlready
              ? `Order ${order!.number} received two successful payments.`
              : `A payment arrived for order ${order!.number}, but the order is "${order!.status}".`,
            `Payment ${paymentId} (${payment.amountToman} toman, reference ${confirmation.refId ?? "-"}) must be returned to the customer.`,
          ].join(" "),
        },
        { type: "payment", id: paymentId },
      );
      return { settled: false as const, reason: "order_already_paid" };
    }

    await tx
      .update(payments)
      .set({
        status: "succeeded",
        succeededAt: new Date(),
        providerRefId: confirmation.refId ?? payment.providerRefId,
        providerPayload: { ...(payment.providerPayload as object), ...(confirmation.payload ?? {}) },
        failureReason: null,
        ...(confirmation.reviewedByUserId
          ? { reviewedByUserId: confirmation.reviewedByUserId, reviewedAt: new Date() }
          : {}),
      })
      .where(eq(payments.id, paymentId));

    await post(tx, {
      kind: "order_payment",
      idempotencyKey: `payment:${paymentId}`,
      reference: { type: "payment", id: paymentId },
      memo: `order ${order!.number}`,
      createdByUserId: confirmation.reviewedByUserId ?? null,
      entries: [
        { account: GATEWAY_ACCOUNT[payment.method as keyof typeof GATEWAY_ACCOUNT], amountToman: -payment.amountToman },
        { account: "revenue", amountToman: payment.amountToman },
      ],
    });

    await markPaidAndFulfil(tx, order!, paymentId);
    await notifyCustomer(tx, order!.userId, "payment_received", {
      order_number: format.number(order!.number),
      amount: format.toman(payment.amountToman),
      plan_name: (await snapshotOf(tx, order!.id)).name,
      method: METHOD_NAMES[payment.method] ?? payment.method,
      order_url: siteUrl.order(order!.id),
    });
    return { settled: true as const };
  });

// ------------------------------------------------------------ housekeeping

/**
 * Unpaid orders lapse, and so do their unfinished payments. An order with a
 * receipt waiting for review does not: the customer has done their part.
 */
export const expireLapsedOrders = async (db: Db) =>
  db.transaction(async (tx) => {
    const lapsed = await tx
      .update(orders)
      .set({ status: "expired" })
      .where(
        and(
          eq(orders.status, "pending"),
          lt(orders.expiresAt, new Date()),
          sql`not exists (select 1 from ${payments} p where p.order_id = ${orders.id} and p.status = 'pending_review')`,
        ),
      )
      .returning({ id: orders.id });
    if (lapsed.length > 0) {
      await tx
        .update(payments)
        .set({ status: "expired" })
        .where(
          and(
            inArray(
              payments.orderId,
              lapsed.map((order) => order.id),
            ),
            inArray(payments.status, ["initiated", "pending"]),
            // The customer can no longer start a payment, but a bank
            // transaction already in flight still needs reconciliation.
            or(ne(payments.method, "zarinpal"), isNull(payments.providerReference)),
          ),
        );
    }
    return lapsed.length;
  });

// ------------------------------------------------------------------- staff

export type StaffOrderView = OrderView & { customer: { id: string; email: string } };

export const staffOrders = async (
  db: Db,
  filter: { userId?: string; status?: OrderRow["status"]; limit: number },
): Promise<StaffOrderView[]> => {
  const rows = await db
    .select({ order: orders, email: accountLabel() })
    .from(orders)
    .innerJoin(users, eq(users.id, orders.userId))
    .where(
      and(
        filter.userId ? eq(orders.userId, filter.userId) : undefined,
        filter.status ? eq(orders.status, filter.status) : undefined,
      ),
    )
    .orderBy(desc(orders.createdAt))
    .limit(filter.limit);
  return Promise.all(
    rows.map(async ({ order, email }) => ({
      ...(await orderView(db, order)),
      customer: { id: order.userId, email },
    })),
  );
};

/**
 * A paid order whose subscription could not be made (no room, at the time):
 * staff make it once there is room. Refused for any other state, so it cannot
 * make a second subscription for an order that already has one.
 */
export const fulfilPaidOrder = async (db: Db, orderId: string) =>
  db.transaction(async (tx) => {
    const [order] = await tx.select().from(orders).where(eq(orders.id, orderId)).for("update");
    if (!order) throw notFound("No such order");
    if (order.status !== "paid") {
      throw new ApiError(409, "CONFLICT", `The order is ${order.status}, not waiting for its subscription`);
    }
    // A renewal is asked again of the worker.
    if (order.kind === "renewal") return orderView(tx, await fulfil(tx, order, null));
    // Staff pressed the button: they are told why at once (which condition
    // no server meets), not alerted again.
    return orderView(tx, await makeSubscriptionFor(tx, order));
  });

// ---------------------------------------------------------------- invoices

/** The buyer's invoice for an order, once it is paid (issued invoices never change). */
export const myInvoice = async (db: Db, userId: string, orderId: string): Promise<InvoiceView> => {
  const order = await orderOf(db, userId, orderId);
  const [invoice] = await db.select().from(invoices).where(eq(invoices.orderId, order.id));
  if (!invoice) throw notFound("This order has no invoice yet");
  const [payment] = await db
    .select()
    .from(payments)
    .where(and(eq(payments.orderId, order.id), eq(payments.status, "succeeded")));
  const customer = invoice.customerSnapshot as { email?: string; displayName?: string };
  const lines = invoice.lines as { description: string; quantity: number; unitPriceToman: number }[];
  return {
    number: invoice.number,
    orderId: order.id,
    orderNumber: order.number,
    issuedAt: invoice.issuedAt.toISOString(),
    lines: lines.map(({ description, quantity, unitPriceToman }) => ({ description, quantity, unitPriceToman })),
    subtotalToman: invoice.subtotalToman,
    discountToman: invoice.discountToman,
    totalToman: invoice.totalToman,
    customer: { email: customer.email ?? "", displayName: customer.displayName ?? "" },
    payment: payment ? { method: payment.method, refId: payment.providerRefId } : null,
  };
};
