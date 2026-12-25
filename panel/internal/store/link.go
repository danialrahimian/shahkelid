package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/danialrahimian/shahkelid/panel/internal/configs"
)

// LinkSubscription is what the customer's link needs of a subscription.
type LinkSubscription struct {
	ID                    string
	MainPanelID           string
	Username              string
	Status                string
	UsedBytes             int64
	DataLimitBytes        *int64
	ExpiresAt             *time.Time
	OnHoldDurationSeconds *int64
	// The main panel's own subscription domain, if it names one.
	SubscriptionBaseURL *string
	// Its panels' subscription links, the main panel first.
	Panels []LinkPanel
}

// LinkPanel is one of a subscription's panels, for its link.
type LinkPanel struct {
	PanelID string
	UserID  *int64
	BaseURL string
	URL     string
	Status  string
}

// gone are the statuses whose link is not served.
var gone = []string{"deleted", "provisioning", "provisioning_failed"}

// SubscriptionByToken reads the subscription a link's token opens, or
// ErrNotFound. Two queries, by the token's unique index and the copies'
// primary key.
func (s *Store) SubscriptionByToken(ctx context.Context, token string) (LinkSubscription, error) {
	var x LinkSubscription
	err := s.Pool.QueryRow(ctx, `
		select s.id::text, s.panel_id::text, s.panel_username, s.status::text, s.used_bytes, s.data_limit_bytes,
			s.expires_at, s.on_hold_duration_seconds::bigint, p.subscription_base_url
		from subscriptions s
		join panels p on p.id = s.panel_id
		where s.access_token = $1 and not (s.status::text = any($2))`, token, gone).Scan(
		&x.ID, &x.MainPanelID, &x.Username, &x.Status, &x.UsedBytes, &x.DataLimitBytes,
		&x.ExpiresAt, &x.OnHoldDurationSeconds, &x.SubscriptionBaseURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, ErrNotFound
	}
	if err != nil {
		return x, err
	}
	rows, err := s.Pool.Query(ctx, `
		select m.panel_id::text, m.panel_user_id::bigint, p.base_url, coalesce(m.panel_subscription_url, '')
		from subscription_panels m join panels p on p.id = m.panel_id
		where m.subscription_id = $1 and (m.panel_subscription_url is not null or m.panel_user_id is not null)
		order by (m.panel_id = $2::uuid) desc, m.created_at, m.panel_id`, x.ID, x.MainPanelID)
	if err != nil {
		return x, err
	}
	x.Panels, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (LinkPanel, error) {
		p := LinkPanel{Status: x.Status}
		return p, row.Scan(&p.PanelID, &p.UserID, &p.BaseURL, &p.URL)
	})
	return x, err
}

// RepairLink updates only the observed URL. A concurrent rotation or deletion wins.
func (s *Store) RepairLink(ctx context.Context, id, token string, p LinkPanel, replacement string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `
		with repaired as (
			update subscription_panels m set panel_subscription_url = $5, updated_at = now()
			from subscriptions s
			where m.subscription_id = $1 and m.panel_id = $2 and coalesce(m.panel_subscription_url, '') = $3
				and m.panel_user_id = $4 and s.id = m.subscription_id and s.access_token = $6
				and not (s.status::text = any($7))
			returning m.subscription_id
		), mirrored as (
			update subscriptions set panel_subscription_url = $5, updated_at = now()
			where id in (select subscription_id from repaired) and panel_id = $2
		)
		select 1 from repaired`, id, p.PanelID, p.URL, p.UserID, replacement, token, gone)
	return tag.RowsAffected() == 1, err
}

// GroupSource is a panel group one of the customer's groups takes.
type GroupSource struct {
	GroupID      string
	PanelID      string
	PanelGroupID int64
	AllHosts     bool
}

// GroupHost is what a group says about one host: picked, named, placed,
// and what the host was when last seen (to find it again when the panel
// renames it). A group keeps a row for every host it has seen.
type GroupHost struct {
	GroupID     string
	PanelID     string
	HostID      string
	Selected    bool
	Name        *string
	SortOrder   *int64
	Fingerprint configs.Fingerprint
}

// Saved is the row as configs.Settle reads it.
func (h GroupHost) Saved() configs.Saved {
	return configs.Saved{HostID: h.HostID, Fingerprint: h.Fingerprint}
}

const groupHostColumns = `group_id::text, panel_id::text, host_id, selected, name, sort_order::bigint,
	fp_name, fp_protocol, fp_network, fp_server, fp_port::bigint, fp_path, fp_sni`

func scanGroupHost(row pgx.CollectableRow) (GroupHost, error) {
	var x GroupHost
	var name *string
	f := &x.Fingerprint
	err := row.Scan(&x.GroupID, &x.PanelID, &x.HostID, &x.Selected, &x.Name, &x.SortOrder,
		&name, &f.Protocol, &f.Network, &f.Server, &f.Port, &f.Path, &f.SNI)
	if name != nil {
		f.Name = *name
	}
	return x, err
}

// LinkGroups is a subscription's groups, in their order, with their
// sources (in theirs) and what each says about its hosts.
type LinkGroups struct {
	GroupIDs []string
	Sources  []GroupSource
	Hosts    []GroupHost
}

// GroupsOfSubscription reads a subscription's groups for its link.
func (s *Store) GroupsOfSubscription(ctx context.Context, subscriptionID string) (LinkGroups, error) {
	var out LinkGroups
	rows, err := s.Pool.Query(ctx, `
		select g.id::text
		from subscription_groups sg
		join groups g on g.id = sg.group_id
		where sg.subscription_id = $1
		order by g.sort_order, g.name`, subscriptionID)
	if err != nil {
		return out, err
	}
	if out.GroupIDs, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(out.GroupIDs) == 0 {
		return out, err
	}
	rows, err = s.Pool.Query(ctx, `
		select gs.group_id::text, gs.panel_id::text, gs.panel_group_id::bigint, gs.all_hosts
		from group_sources gs
		join panels p on p.id = gs.panel_id
		where gs.group_id = any($1::uuid[])
		order by gs.sort_order, p.name, gs.panel_group_id`, out.GroupIDs)
	if err != nil {
		return out, err
	}
	out.Sources, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (GroupSource, error) {
		var x GroupSource
		return x, row.Scan(&x.GroupID, &x.PanelID, &x.PanelGroupID, &x.AllHosts)
	})
	if err != nil {
		return out, err
	}
	rows, err = s.Pool.Query(ctx, `select `+groupHostColumns+` from group_hosts where group_id = any($1::uuid[])`, out.GroupIDs)
	if err != nil {
		return out, err
	}
	out.Hosts, err = pgx.CollectRows(rows, scanGroupHost)
	return out, err
}

// UsedPanelGroup is a panel group one of the shop's groups takes from.
type UsedPanelGroup struct {
	Panel        Panel
	PanelGroupID int64
}

// UsedPanelGroups lists the panel groups the shop's groups take from, on
// panels switched on: the ones whose hosts customers' links need.
func (s *Store) UsedPanelGroups(ctx context.Context) ([]UsedPanelGroup, error) {
	rows, err := s.Pool.Query(ctx, `
		select distinct on (p.id, gs.panel_group_id) `+panelColumnsOf("p")+`, gs.panel_group_id::bigint
		from group_sources gs join panels p on p.id = gs.panel_id
		where p.is_active
		order by p.id, gs.panel_group_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (UsedPanelGroup, error) {
		var x UsedPanelGroup
		p := &x.Panel
		return x, row.Scan(&p.ID, &p.Name, &p.Driver, &p.BaseURL, &p.CredentialsSealed, &p.SubscriptionBaseURL, &x.PanelGroupID)
	})
}

func panelColumnsOf(alias string) string {
	return alias + ".id::text, " + alias + ".name, " + alias + ".driver::text, " + alias + ".base_url, " +
		alias + ".credentials_enc, " + alias + ".subscription_base_url"
}
