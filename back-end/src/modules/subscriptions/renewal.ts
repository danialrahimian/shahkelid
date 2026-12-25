import type { PublicPlan, TrafficReset } from "@shah-kelid/contracts";
import { and, eq } from "drizzle-orm";

import type { Db, Executor } from "../../platform/db/client";
import { ApiError, notFound } from "../../platform/http/api-error";
import { recordEvent } from "../../platform/outbox/outbox";
import { orderItems, orders } from "../billing/schema";
import { format, notifyCustomer, siteUrl } from "../notifications/notify";
import type { PanelUser } from "../provisioning/driver";
import { driverFor } from "../provisioning/drivers";
import { subscriptionEvents, subscriptionGroups, subscriptionPanels, subscriptions } from "./schema";
import { MISSING, isMade, limitFor, memberFromPanel, membersOf, saveMember, subscriptionFrom, totalsOf, type MemberRow } from "./members";
import { recordHistory } from "./service";
import { groupIdsOfPlan, panelsOfGroups } from "../groups/service";
import { alignGroups } from "../provisioning/groups";

/**
 * Renewing: more time and more volume on a subscription the customer
 * already has, on the same panel user, so their link never changes.
 *
 * The rule (your decision in M6): the renewal takes effect at once and
 * nothing already paid for is lost. The plan's days are added to the
 * current expiry and its volume to what is left. An expired subscription
 * starts again from today with the plan's volume. One still waiting for its
 * first connection gets the days added to the time that will start then.
 *
 * Applying it is a call to the panel, retried if the panel is down. A retry
 * must not add the time twice, so the target (the new expiry and the new
 * limit, as absolute values) is worked out once, from what the panel said
 * the first time, and recorded; every attempt sets that same target.
 */

export const RENEWAL_TOPIC = "order.renewal_paid";

/** What can be renewed: on the panel and not switched off by staff. */
export const RENEWABLE = ["on_hold", "active", "limited", "expired"] as const;

/** Group IDs and reset strategy are absent on older order snapshots. */
export type Snapshot = PublicPlan & { trafficReset?: TrafficReset; groupIds?: string[] };

/**
 * Checks that this customer may renew this subscription with this plan,
 * before they are asked to pay for it.
 */
export const assertRenewable = async (executor: Executor, userId: string, subscriptionId: string, groupIds: string[]) => {
  const [subscription] = await executor
    .select()
    .from(subscriptions)
    .where(and(eq(subscriptions.id, subscriptionId), eq(subscriptions.userId, userId)));
  if (!subscription) throw notFound("No such subscription");
  if (!(RENEWABLE as readonly string[]).includes(subscription.status)) {
    throw new ApiError(409, "NOT_RENEWABLE", `The subscription is ${subscription.status}`);
  }
  // Renewed where it already is: the plan's groups must take from at least
  // one panel the subscription is on.
  const sold = await panelsOfGroups(executor, groupIds);
  const on = await executor
    .select({ panelId: subscriptionPanels.panelId })
    .from(subscriptionPanels)
    .where(eq(subscriptionPanels.subscriptionId, subscription.id));
  if (!sold.some((entry) => on.some((member) => member.panelId === entry.panelId))) {
    throw new ApiError(409, "PLAN_NOT_ON_SALE", "That plan is not sold on any of this subscription's panels");
  }
  return subscription;
};

/** The order is paid: ask the worker to apply it (inside the payment's transaction). */
export const requestRenewal = async (tx: Executor, order: typeof orders.$inferSelect) => {
  await recordHistory(tx, order.subscriptionId!, "renewal_paid", "system", {}, order.id);
  await recordEvent(tx, { topic: RENEWAL_TOPIC, aggregateType: "order", aggregateId: order.id });
};

type Target = {
  dataLimitBytes: number | null;
  deviceLimit: number | null;
  trafficReset: TrafficReset;
  /** ISO time; absent while on hold. */
  expiresAt?: string;
  onHoldDurationSeconds?: number;
  activate: boolean;
};

/** The new limits, as absolute values, from what the panel has now and the plan bought. */
export const renewalTarget = (
  user: Pick<PanelUser, "status" | "dataLimitBytes" | "usedBytes" | "expiresAt" | "onHoldDurationSeconds">,
  plan: Snapshot,
  now = new Date(),
): Target => {
  const days = plan.durationDays;
  const common = {
    deviceLimit: plan.deviceLimit,
    trafficReset: plan.trafficReset ?? "no_reset",
  };

  if (user.status === "on_hold") {
    return {
      ...common,
      dataLimitBytes:
        plan.dataLimitBytes === null || user.dataLimitBytes === null ? null : user.dataLimitBytes + plan.dataLimitBytes,
      onHoldDurationSeconds: (user.onHoldDurationSeconds ?? 0) + days * 86400,
      activate: false,
    };
  }

  const expired = user.status === "expired" || (user.expiresAt !== null && user.expiresAt <= now);
  const left = expired || user.dataLimitBytes === null ? 0 : Math.max(0, user.dataLimitBytes - user.usedBytes);
  // The panel counts usage up from the start of the period: the new limit is
  // what has been used, plus what was left, plus the plan.
  const dataLimitBytes = plan.dataLimitBytes === null ? null : user.usedBytes + left + plan.dataLimitBytes;
  const from = expired || user.expiresAt === null ? now : user.expiresAt;
  return {
    ...common,
    dataLimitBytes,
    expiresAt: new Date(from.getTime() + days * 86400_000).toISOString(),
    activate: true,
  };
};

// Lock only this service. "no key update" still allows other orders and
// history entries to reference it. Recheck after waiting for another worker.
const lockRenewal = async (tx: Executor, orderId: string, subscriptionId: string) => {
  const [service] = await tx.select().from(subscriptions)
    .where(eq(subscriptions.id, subscriptionId)).for("no key update");
  const [order] = await tx.select().from(orders).where(eq(orders.id, orderId));
  if (order?.status !== "paid") return null;
  if (!service || !(RENEWABLE as readonly string[]).includes(service.status)) {
    throw new Error(`Cannot renew a subscription that is ${service?.status ?? "missing"}`);
  }
  return service;
};

// Commit the absolute target BEFORE any panel write. A failed request may
// have reached the panel. A different order must wait for this one to finish
// before reading the resulting balance, including between worker retries.
const planRenewal = async (tx: Executor, orderId: string, subscriptionId: string, plan: Snapshot) => {
  const subscription = await lockRenewal(tx, orderId, subscriptionId);
  if (!subscription) return null;
  const [pending] = await tx
    .select({ id: orders.id, details: subscriptionEvents.details })
    .from(subscriptionEvents)
    .innerJoin(orders, eq(orders.id, subscriptionEvents.orderId))
    .where(and(
      eq(subscriptionEvents.subscriptionId, subscriptionId),
      eq(subscriptionEvents.kind, "renewal_planned"),
      eq(orders.status, "paid"),
    ));
  if (pending) {
    if (pending.id !== orderId) throw new Error("Another renewal is in progress");
    return (pending.details as { target: Target }).target;
  }

  const fresh: MemberRow[] = [];
  for (const member of (await membersOf(tx, subscriptionId)).filter(isMade)) {
    const user = await driverFor(member.panel).getUser(subscription.panelUsername);
    if (!user) throw new Error("The subscription is not on its panel");
    const change = memberFromPanel(user);
    await saveMember(tx, member, change);
    fresh.push({ ...member, ...change });
  }
  if (!fresh.length) throw new Error("The subscription is not on its panel");
  const now = totalsOf(subscription.dataLimitBytes, fresh);
  if (now.status === "disabled") throw new Error("The panel user is disabled");
  const target = renewalTarget({
    status: now.status as PanelUser["status"],
    dataLimitBytes: subscription.dataLimitBytes,
    usedBytes: now.usedBytes,
    expiresAt: now.expiresAt,
    onHoldDurationSeconds: now.onHoldDurationSeconds,
  }, plan);
  await recordHistory(tx, subscriptionId, "renewal_planned", "system", { target }, orderId);
  return target;
};

/** Retries set the same target. Only one worker can apply it at a time. */
export const applyRenewal = async (db: Db, orderId: string) => {
  const [order] = await db.select().from(orders).where(eq(orders.id, orderId));
  if (!order || order.kind !== "renewal" || order.status !== "paid") return "not_waiting" as const;
  const subscriptionId = order.subscriptionId!;
  const [item] = await db.select().from(orderItems).where(eq(orderItems.orderId, orderId));
  const plan = item!.planSnapshot as Snapshot;
  const target = await db.transaction((tx) => planRenewal(tx, orderId, subscriptionId, plan));
  if (!target) return "not_waiting" as const;
  const applied = await db.transaction(async (tx) => {
    const subscription = await lockRenewal(tx, orderId, subscriptionId);
    if (!subscription) return false;
    const groupIds = plan.groupIds ?? await groupIdsOfPlan(tx, plan.id);
    if (groupIds.length > 0) {
      await tx.delete(subscriptionGroups).where(eq(subscriptionGroups.subscriptionId, subscriptionId));
      await tx.insert(subscriptionGroups).values(groupIds.map((groupId) => ({ subscriptionId, groupId })));
    }

    // The same target on every panel; each panel's limit is what it counted
    // itself plus what the renewed subscription has left overall.
    const members = (await membersOf(tx, subscription.id)).filter(isMade);
    if (!members.length || members.some((member) => member.lastError === MISSING)) throw new Error("The subscription is not on its panel");
    const used = members.reduce((sum, member) => sum + member.usedBytes, 0);
    for (const member of members) {
      const user = await driverFor(member.panel).updateLimits(subscription.panelUsername, {
        dataLimitBytes: limitFor(target.dataLimitBytes, member, used),
        deviceLimit: target.deviceLimit,
        trafficReset: target.trafficReset,
        ...(target.expiresAt ? { expiresAt: new Date(target.expiresAt) } : {}),
        ...(target.onHoldDurationSeconds !== undefined ? { onHoldDurationSeconds: target.onHoldDurationSeconds } : {}),
        activate: target.activate && member.panelStatus !== "disabled",
      });
      await saveMember(tx, member, memberFromPanel(user));
    }

    const renewed = subscriptionFrom(
      { dataLimitBytes: target.dataLimitBytes, panelId: subscription.panelId },
      await membersOf(tx, subscription.id),
    );
    await tx.update(orders).set({ status: "fulfilled", fulfilledAt: new Date() }).where(eq(orders.id, orderId));
    await tx
      .update(subscriptions)
      .set({ ...renewed, dataLimitBytes: target.dataLimitBytes, deviceLimit: target.deviceLimit, trafficReset: target.trafficReset, planId: plan.id })
      .where(eq(subscriptions.id, subscription.id));
    await recordHistory(tx, subscription.id, "renewed", "system", { planId: plan.id, days: plan.durationDays }, order.id);
    await notifyCustomer(tx, subscription.userId, "subscription_renewed", {
      plan_name: plan.name,
      expires_on: renewed.expiresAt
        ? format.date(renewed.expiresAt)
        : "اولین اتصال + " + format.days(Math.round((renewed.onHoldDurationSeconds ?? 0) / 86400)),
      remaining: format.gb(target.dataLimitBytes === null ? null : Math.max(0, target.dataLimitBytes - renewed.usedBytes)),
      account_url: siteUrl.account(),
    });
    return true;
  });
  if (!applied) return "not_waiting" as const;
  await alignGroups(db, subscriptionId).catch(() => undefined);
  return "renewed" as const;
};
