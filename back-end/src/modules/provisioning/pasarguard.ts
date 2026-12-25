import type { PanelCredentials, PanelGroup, TrafficReset } from "@shah-kelid/contracts";

import {
  PanelRejectedError,
  PanelUnavailableError,
  type LimitsChange,
  type NewPanelUser,
  type PanelDriver,
  type PanelHealth,
  type PanelUser,
  type PanelUserStatus,
} from "./driver";

/**
 * PasarGuard (https://github.com/PasarGuard/panel), API and public subscription formats.
 *
 * Signing in: an API key goes in the X-Api-Key header. With a panel account
 * instead, a token from POST /api/admin/token is kept and reused, and fetched
 * again once when the panel says it has expired (tokens last a day).
 *
 * Every request has a timeout. Without one, a panel that accepts the
 * connection and then says nothing would hold a worker forever.
 */

const TIMEOUT_MS = 10_000;

/** PasarGuard's user, as it arrives (only the fields we read). */
type RawUser = {
  id: number;
  username: string;
  status: PanelUserStatus;
  data_limit: number | null;
  used_traffic: number;
  lifetime_used_traffic?: number;
  expire: string | number | null;
  on_hold_expire_duration: number | null;
  hwid_limit: number | null;
  group_ids: number[] | null;
  online_at: string | null;
  subscription_url: string;
};

type RawGroup = { id: number; name: string; inbound_tags?: string[] | null; is_disabled?: boolean };

const RESET_STRATEGY: Record<TrafficReset, string> = {
  no_reset: "no_reset",
  daily: "day",
  weekly: "week",
  monthly: "month",
};

/** PasarGuard sends datetimes without a zone; they are UTC. */
const utcDate = (value: string | number | null): Date | null => {
  if (value == null || value === 0 || value === "") return null;
  if (typeof value === "number") return new Date(value * 1000);
  return new Date(/[zZ]|[+-]\d\d:?\d\d$/.test(value) ? value : `${value}Z`);
};

export type FetchLike = typeof fetch;

export class PasarGuardDriver implements PanelDriver {
  /** Shared, so requests made at the same moment wait for one sign-in. */
  private token: Promise<string> | undefined;

  constructor(
    private readonly baseUrl: string,
    private readonly credentials: PanelCredentials,
    private readonly fetchImpl: FetchLike = fetch,
  ) {
    this.baseUrl = baseUrl.replace(/\/+$/, "");
  }

  // ------------------------------------------------------------- transport

  private async send(path: string, init: RequestInit & { json?: unknown } = {}): Promise<Response> {
    const { json, ...rest } = init;
    const headers = new Headers(rest.headers);
    headers.set("accept", "application/json");
    if (json !== undefined) headers.set("content-type", "application/json");

    try {
      return await this.fetchImpl(`${this.baseUrl}${path}`, {
        ...rest,
        headers,
        body: json !== undefined ? JSON.stringify(json) : rest.body,
        signal: AbortSignal.timeout(TIMEOUT_MS),
        redirect: "error",
      });
    } catch (error) {
      throw new PanelUnavailableError(`Could not reach the panel: ${(error as Error).message}`, {
        cause: error,
      });
    }
  }

  private async signIn(): Promise<string> {
    if (this.credentials.kind !== "password") throw new Error("No account to sign in with");
    const form = new URLSearchParams({
      username: this.credentials.username,
      password: this.credentials.password,
    });
    const response = await this.send("/api/admin/token", {
      method: "POST",
      body: form,
      headers: { "content-type": "application/x-www-form-urlencoded" },
    });
    const body = await this.read<{ access_token: string }>(response, "sign in");
    if (!body?.access_token?.trim()) throw new PanelUnavailableError("Sign in: missing access token");
    return body.access_token;
  }

  private async authorized(path: string, init: RequestInit & { json?: unknown } = {}) {
    let used: Promise<string> | undefined;
    const attempt = async (): Promise<Response> => {
      const headers = new Headers(init.headers);
      if (this.credentials.kind === "api_key") {
        headers.set("x-api-key", this.credentials.apiKey);
      } else {
        this.token ??= this.signIn().catch((error: unknown) => {
          this.token = undefined; // the next request tries again
          throw error;
        });
        used = this.token;
        headers.set("authorization", `Bearer ${await used}`);
      }
      return this.send(path, { ...init, headers });
    };

    const response = await attempt();
    // An expired token: sign in again, once.
    if (response.status === 401 && this.credentials.kind === "password") {
      if (this.token === used) this.token = undefined;
      await response.body?.cancel();
      return attempt();
    }
    return response;
  }

  /** The body of a successful answer, or the right error for a failed one. */
  private async read<T>(response: Response, what: string): Promise<T> {
    if (response.ok) {
      if (response.status === 204) return undefined as T;
      try {
        return (await response.json()) as T;
      } catch {
        throw new PanelUnavailableError(`${what}: invalid JSON response`);
      }
    }
    const detail = await response.text().catch(() => "");
    const summary = `${what}: HTTP ${response.status} ${detail.slice(0, 300)}`.trim();
    if (response.status >= 500 || response.status === 429 || response.status === 408) {
      throw new PanelUnavailableError(summary);
    }
    throw new PanelRejectedError(response.status, summary);
  }

  private userPath(username: string, suffix = "") {
    return `/api/user/by-username/${encodeURIComponent(username)}${suffix}`;
  }

  private subscriptionUrl(raw: string, suffix = "") {
    const base = new URL(`${this.baseUrl}/`);
    const url = typeof raw === "string" && raw.trim() ? URL.parse(raw.trim(), base.href) : null;
    if (!url || !["http:", "https:"].includes(url.protocol) || url.username || url.password ||
        !url.pathname.replace(/\/+$/, "") ||
        (url.origin === base.origin && url.pathname.replace(/\/+$/, "") === base.pathname.replace(/\/+$/, ""))) {
      throw new PanelUnavailableError("Missing or invalid subscription URL");
    }
    url.hash = "";
    url.pathname = url.pathname.replace(/\/+$/, "") + suffix;
    return url.href;
  }

  private toUser(raw: RawUser): PanelUser {
    return {
      id: raw.id,
      username: raw.username,
      status: raw.status,
      dataLimitBytes: raw.data_limit ? raw.data_limit : null,
      usedBytes: raw.used_traffic ?? 0,
      lifetimeUsedBytes: raw.lifetime_used_traffic ?? raw.used_traffic ?? 0,
      expiresAt: utcDate(raw.expire),
      onHoldDurationSeconds: raw.on_hold_expire_duration ?? null,
      deviceLimit: raw.hwid_limit ? raw.hwid_limit : null,
      groupIds: raw.group_ids ?? [],
      onlineAt: utcDate(raw.online_at),
      // Relative when the panel has no subscription domain set.
      subscriptionUrl: this.subscriptionUrl(raw.subscription_url),
    };
  }

  // ------------------------------------------------------------ operations

  async health(): Promise<PanelHealth> {
    const response = await this.authorized("/api/system");
    // Resellers can have users.read without system.read.
    if (response.status === 403) {
      await response.body?.cancel();
      await this.listUsers({ offset: 0, limit: 1 });
      return { version: null };
    }
    const body = await this.read<{ version?: string }>(response, "read the panel's status");
    return { version: body.version ?? null };
  }

  async listGroups(): Promise<PanelGroup[]> {
    // The full list says which inbounds each group grants. A reseller
    // account may not read it, only ids and names: that is enough, the
    // configs are read from a subscription (groups/catalog.ts).
    const response = await this.authorized("/api/groups");
    if (response.status === 403) {
      const simple = await this.read<{ groups: { id: number; name: string }[] }>(
        await this.authorized("/api/groups/simple"),
        "list groups",
      );
      return simple.groups.map(({ id, name }) => ({ id, name }));
    }
    const body = await this.read<{ groups: RawGroup[] }>(response, "list groups");
    return body.groups.map(({ id, name, inbound_tags }) => ({ id, name, inboundTags: inbound_tags ?? [] }));
  }

  private async readSubscription(raw: string, suffix: string, agent?: string): Promise<string | null> {
    const url = this.subscriptionUrl(raw, suffix);
    try {
      const response = await this.fetchImpl(url, {
        headers: agent ? { "user-agent": agent } : {},
        signal: AbortSignal.timeout(TIMEOUT_MS),
        redirect: "error",
      });
      if (response.status !== 200) {
        await response.body?.cancel();
        if ([404, 406].includes(response.status)) return null;
        const message = `Read subscription: HTTP ${response.status}`;
        if (response.status >= 500 || [408, 429].includes(response.status)) throw new PanelUnavailableError(message);
        throw new PanelRejectedError(response.status, message);
      }
      return await response.text();
    } catch (error) {
      if (error instanceof PanelRejectedError || error instanceof PanelUnavailableError) throw error;
      throw new PanelUnavailableError("Could not read the subscription");
    }
  }

  async readLinks(subscriptionUrl: string): Promise<string> {
    for (const suffix of ["/links", "/links_base64", ""]) {
      const text = await this.readSubscription(subscriptionUrl, suffix, suffix ? undefined : "v2rayNG/1.9.0");
      if (!text) continue;
      const compact = text.replace(/\s+/g, "");
      const links = /^[A-Za-z0-9+/_-]+=*$/.test(compact) ? Buffer.from(compact, "base64").toString("utf8") : text;
      const lines = links.split(/\r?\n/).map((line) => line.trim()).filter((line) => line && !line.startsWith("#"));
      if (lines.length && lines.every((line) => /^[a-z][a-z0-9+.-]*:\/\/\S+$/i.test(line))) return links;
    }
    throw new PanelUnavailableError("No readable subscription links");
  }

  async readConfigs(subscriptionUrl: string): Promise<string> {
    const text = await this.readSubscription(subscriptionUrl, "/xray");
    if (text) {
      try {
        const configs: unknown = JSON.parse(text);
        if (Array.isArray(configs) && configs.length && configs.every((config) => typeof config?.remarks === "string")) return text;
      } catch {
        // A proxy may give a page or a truncated response. Try the link formats.
      }
    }
    return this.readLinks(subscriptionUrl);
  }

  async createUser(user: NewPanelUser): Promise<PanelUser> {
    const timing = user.startsOnFirstUse
      ? {
          status: "on_hold",
          on_hold_expire_duration: user.durationSeconds,
          on_hold_timeout: user.startsAtLatest.toISOString(),
          expire: null,
        }
      : { status: "active", expire: user.expiresAt?.toISOString() ?? null };

    const response = await this.authorized("/api/user", {
      method: "POST",
      json: {
        username: user.username,
        ...timing,
        // 0 is PasarGuard's "unlimited".
        data_limit: user.dataLimitBytes ?? 0,
        data_limit_reset_strategy: RESET_STRATEGY[user.trafficReset],
        hwid_limit: user.deviceLimit ?? null,
        group_ids: user.groupIds,
        note: user.note ?? null,
      },
    });
    return this.toUser(await this.read<RawUser>(response, "create the user"));
  }

  async getUser(username: string): Promise<PanelUser | null> {
    const response = await this.authorized(this.userPath(username));
    if (response.status === 404) return null;
    return this.toUser(await this.read<RawUser>(response, "read the user"));
  }

  async updateLimits(username: string, change: LimitsChange): Promise<PanelUser> {
    const body: Record<string, unknown> = {};
    if (change.dataLimitBytes !== undefined) body.data_limit = change.dataLimitBytes ?? 0;
    if (change.deviceLimit !== undefined) body.hwid_limit = change.deviceLimit;
    if (change.trafficReset !== undefined) {
      body.data_limit_reset_strategy = RESET_STRATEGY[change.trafficReset];
    }
    if (change.groupIds !== undefined) body.group_ids = change.groupIds;
    if (change.expiresAt !== undefined) body.expire = change.expiresAt?.toISOString() ?? 0;
    if (change.onHoldDurationSeconds !== undefined) body.on_hold_expire_duration = change.onHoldDurationSeconds;
    if (change.activate) body.status = "active";

    const response = await this.authorized(this.userPath(username), { method: "PUT", json: body });
    return this.toUser(await this.read<RawUser>(response, "change the user"));
  }

  async resetUsage(username: string): Promise<PanelUser> {
    const response = await this.authorized(this.userPath(username, "/reset"), { method: "POST" });
    return this.toUser(await this.read<RawUser>(response, "reset the usage"));
  }

  async revokeSubscription(username: string): Promise<PanelUser> {
    const response = await this.authorized(this.userPath(username, "/revoke_sub"), {
      method: "POST",
    });
    return this.toUser(await this.read<RawUser>(response, "revoke the link"));
  }

  async setEnabled(username: string, enabled: boolean): Promise<PanelUser> {
    const response = await this.authorized(this.userPath(username, "/disabled"), {
      method: "PUT",
      json: { disabled: !enabled },
    });
    return this.toUser(await this.read<RawUser>(response, enabled ? "enable" : "disable"));
  }

  async deleteUser(username: string): Promise<void> {
    const response = await this.authorized(this.userPath(username), { method: "DELETE" });
    if (response.status === 404) return;
    await this.read<void>(response, "delete the user");
  }

  async listUsers({ offset, limit }: { offset: number; limit: number }) {
    // PasarGuard leaves subscription_url empty unless load_sub is explicit.
    const query = new URLSearchParams({ offset: String(offset), limit: String(limit), load_sub: "true", sort: "username" });
    const response = await this.authorized(`/api/users?${query}`);
    const body = await this.read<{ users: RawUser[]; total: number }>(response, "list users");
    if (!Array.isArray(body?.users) || !Number.isInteger(body.total) || body.total < body.users.length) {
      throw new PanelUnavailableError("Invalid users page");
    }
    return { users: body.users.map((raw) => this.toUser(raw)), total: body.total };
  }
}
