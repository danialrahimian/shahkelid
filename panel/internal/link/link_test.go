package link

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danialrahimian/shahkelid/panel/internal/configs"
	"github.com/danialrahimian/shahkelid/panel/internal/fakepanel"
	"github.com/danialrahimian/shahkelid/panel/internal/panels"
	"github.com/danialrahimian/shahkelid/panel/internal/store"
	"github.com/danialrahimian/shahkelid/panel/internal/testdb"
)

func ptr[T any](v T) *T { return &v }

// ------------------------------------------------------------------ apps

// TestThePagePasarGuardsWay: a browser (it accepts text/html) gets the
// page; anything else gets configs, in whatever format the panel's rules
// choose for it.
func TestThePagePasarGuardsWay(t *testing.T) {
	tests := map[string]bool{
		"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8": true,
		"text/html":        true,
		"*/*":              false,
		"":                 false,
		"application/json": false,
	}
	for accept, want := range tests {
		if got := wantsPage(accept); got != want {
			t.Errorf("%q: %v; want %v", accept, got, want)
		}
	}
}

func TestLimiter(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLimiter(2, time.Minute, func() time.Time { return at })
	if !l.allow("a") || !l.allow("a") || l.allow("a") {
		t.Fatal("two a minute")
	}
	if !l.allow("b") {
		t.Fatal("each address has its own")
	}
	at = at.Add(time.Minute)
	if !l.allow("a") {
		t.Fatal("a new minute starts again")
	}
}

// ------------------------------------------------------------ the link

type world struct {
	t          *testing.T
	s          *store.Store
	panel      *fakepanel.Panel
	panelID    string
	plan       string
	group      string
	server     *httptest.Server
	node       *httptest.Server
	catalog    *Catalog
	nodeHit    string
	nodeClient string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, s: testdb.Open(t), panel: fakepanel.New()}
	t.Cleanup(w.panel.Close)
	w.panelID = testdb.Panel(t, w.s, "Panel", w.panel.URL())
	w.plan = testdb.Plan(t, w.s)
	w.group = testdb.Group(t, w.s, "Germany", testdb.Source{PanelID: w.panelID, PanelGroupID: 2, AllHosts: true})
	w.node = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.nodeHit = r.URL.Path
		w.nodeClient = r.Header.Get("X-Forwarded-For")
		_, _ = io.WriteString(rw, "from node")
	}))
	t.Cleanup(w.node.Close)
	clients := panels.New(testdb.Key)
	w.catalog = &Catalog{Panels: func(p store.Panel) (ProbePanel, error) { return clients.For(p) }}
	handler := &Handler{Store: w.s, Catalog: w.catalog, AppURL: w.node.URL, PublicURL: "https://shop.test"}
	w.server = httptest.NewServer(http.StripPrefix("", handler))
	t.Cleanup(w.server.Close)
	return w
}

// customer makes a live subscription on the fake panel, carrying the group.
func (w *world) customer(groups ...int64) (token, username string) {
	w.t.Helper()
	if len(groups) == 0 {
		groups = []int64{2}
	}
	id, username := testdb.Subscription(w.t, w.s, testdb.Sub{PlanID: w.plan, Limit: ptr(50 * gb), Groups: []string{w.group}, Copies: []testdb.Copy{
		{PanelID: w.panelID, PanelUserID: ptr(int64(900)), Status: "active", Limit: ptr(50 * gb), GroupIDs: groups},
	}})
	w.panel.Mu.Lock()
	user := &fakepanel.User{ID: 900, Username: username, Status: "active", DataLimit: 50 * gb, GroupIDs: groups, Token: "cust" + username}
	w.panel.Users[username] = user
	w.panel.Mu.Unlock()
	url := w.panel.URL() + "/sub/" + user.Token
	if _, err := w.s.Pool.Exec(context.Background(), `update subscription_panels set panel_subscription_url = $2 where subscription_id = $1`, id, url); err != nil {
		w.t.Fatal(err)
	}
	row := testdb.Row(w.t, w.s, `select access_token from subscriptions where id = $1`, id)
	return row["access_token"].(string), username
}

func (w *world) get(path, userAgent string, header ...string) (*http.Response, string) {
	w.t.Helper()
	request, _ := http.NewRequest(http.MethodGet, w.server.URL+path, nil)
	request.Header.Set("user-agent", userAgent)
	for i := 0; i+1 < len(header); i += 2 {
		request.Header.Set(header[i], header[i+1])
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		w.t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	return response, string(body)
}

func names(t *testing.T, body string) []string {
	t.Helper()
	text := body
	if decoded, err := base64.StdEncoding.DecodeString(body); err == nil {
		text = string(decoded)
	}
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, configs.FingerprintOfLink(line).Name)
		}
	}
	return out
}

// hostID finds our id of a panel host by the start of its name.
func (w *world) hostID(panelGroupID int64, prefix string) string {
	w.t.Helper()
	p, err := w.s.FindPanel(context.Background(), w.panelID)
	if err != nil {
		w.t.Fatal(err)
	}
	hosts, err := w.catalog.Read(context.Background(), p, panelGroupID)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, h := range hosts {
		if strings.HasPrefix(h.Name, prefix) {
			return h.ID
		}
	}
	w.t.Fatalf("no host %q", prefix)
	return ""
}

func (w *world) setHost(hostID string, selected bool, name *string, place *int) {
	w.t.Helper()
	_, err := w.s.Pool.Exec(context.Background(), `insert into group_hosts (group_id, panel_id, host_id, selected, name, sort_order)
		values ($1, $2, $3, $4, $5, $6)
		on conflict (group_id, panel_id, host_id) do update set selected = excluded.selected, name = excluded.name, sort_order = excluded.sort_order`,
		w.group, w.panelID, hostID, selected, name, place)
	if err != nil {
		w.t.Fatal(err)
	}
	w.catalog.Forget()
}

const oldV2rayNG = "v2rayNG/1.8.0"

func TestEveryHostAsThePanelGivesThem(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()

	response, body := w.get("/s/"+token, oldV2rayNG)

	if response.StatusCode != 200 {
		t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	if got := strings.Join(names(t, body), ","); got != "🇩🇪 DE-1 "+username+",🇩🇪 DE-2 [vmess]" {
		t.Fatalf("names %s", got)
	}
	if strings.Contains(body, w.panel.URL()) || strings.Contains(response.Header.Get("profile-web-page-url"), w.panel.URL()) {
		t.Fatal("the panel's address reached the customer")
	}
	if response.Header.Get("profile-web-page-url") != "https://shop.test/s/"+token || response.Header.Get("cache-control") != "no-store" {
		t.Fatalf("headers %v", response.Header)
	}
	if !strings.Contains(response.Header.Get("subscription-userinfo"), "total=53687091200") {
		t.Fatal("the panel's usage header is passed on")
	}
	if w.panel.User("skprobe_g2") == nil {
		t.Fatal("the group's hosts are read through the shop's own subscription")
	}
}

func TestPickedRenamedAndOrdered(t *testing.T) {
	w := newWorld(t)
	testdb.SetSources(t, w.s, w.group, testdb.Source{PanelID: w.panelID, PanelGroupID: 2, AllHosts: false})
	token, _ := w.customer()
	de1, de2 := w.hostID(2, "🇩🇪 DE-1"), w.hostID(2, "🇩🇪 DE-2")
	w.setHost(de1, true, ptr("Germany {DATA_LEFT}"), ptr(1))
	w.setHost(de2, true, nil, ptr(0))

	_, body := w.get("/s/"+token, oldV2rayNG)

	if got := strings.Join(names(t, body), ","); got != "🇩🇪 DE-2 [vmess],Germany 50.0 GB" {
		t.Fatalf("names %s", got)
	}

	w.setHost(de2, false, nil, ptr(0))
	_, body = w.get("/s/"+token, oldV2rayNG)
	if got := strings.Join(names(t, body), ","); got != "Germany 50.0 GB" {
		t.Fatalf("a host left out is not given: %s", got)
	}
}

// TestXrayAppsGetFullXrayConfigs: where the panel's admin gives Xray apps
// custom JSON, they get it, shaped.
func TestXrayAppsGetFullXrayConfigs(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()
	w.panel.Mu.Lock()
	w.panel.CustomJSON = true
	w.panel.Mu.Unlock()
	w.setHost(w.hostID(2, "🇩🇪 DE-2"), false, ptr("Fast"), nil)

	response, body := w.get("/s/"+token, "v2rayNG/1.9.45")

	if !strings.HasPrefix(response.Header.Get("content-type"), "application/json") {
		t.Fatalf("content type %q", response.Header.Get("content-type"))
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("not Xray JSON: %v\n%s", err, body)
	}
	if len(list) != 2 || list[1]["remarks"] != "Fast" {
		t.Fatalf("configs %v", list)
	}
	if !strings.Contains(body, `"dialerProxy": "fragment"`) {
		t.Fatal("the fragment settings a link cannot carry are kept")
	}
}

// TestXrayAppsGetWhatThePanelGivesThem: without custom JSON on the panel,
// Happ, v2rayN and the rest get links, as on the panel's own link: the
// shop never asks for a format the app did not ask for.
func TestXrayAppsGetWhatThePanelGivesThem(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()

	for _, app := range []string{"Happ/1.70.0", "v2rayN/7.4.2", "v2rayNG/1.9.45", "Streisand/1.6.20"} {
		response, body := w.get("/s/"+token, app)
		if response.StatusCode != 200 || strings.HasPrefix(response.Header.Get("content-type"), "application/json") {
			t.Fatalf("%s: status %d type %q", app, response.StatusCode, response.Header.Get("content-type"))
		}
		if got := strings.Join(names(t, body), ","); got != "🇩🇪 DE-1 "+username+",🇩🇪 DE-2 [vmess]" {
			t.Fatalf("%s: names %s", app, got)
		}
	}
	w.panel.Mu.Lock()
	xray := w.panel.Calls["GET /sub/cust"+username+"/xray"]
	w.panel.Mu.Unlock()
	if xray != 0 {
		t.Fatal("the shop asked for a format the app did not ask for")
	}
}

// TestThePageAlwaysGetsLinks: the shop's page asks for the list of links
// from a browser. Where the panel's admin switched the links formats off and
// a proxy in front of the panel shows browsers an HTML page, it still gets
// the links (shaped), never that page.
func TestThePageAlwaysGetsLinks(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()
	w.setHost(w.hostID(2, "🇩🇪 DE-2"), false, ptr("Fast"), nil)
	w.panel.Mu.Lock()
	w.panel.LinksOff, w.panel.Decoy = true, true
	w.panel.Mu.Unlock()

	response, body := w.get("/s/"+token+"/links", "Mozilla/5.0 (iPhone)", "accept", "application/json, text/plain, */*")

	if response.StatusCode != 200 || strings.Contains(body, "<html") {
		t.Fatalf("status %d: %.200s", response.StatusCode, body)
	}
	if got := strings.Join(names(t, body), ","); got != "🇩🇪 DE-1 "+username+",Fast" {
		t.Fatalf("names %s", got)
	}
	if !strings.HasPrefix(response.Header.Get("content-type"), "text/plain") {
		t.Fatalf("content type %q", response.Header.Get("content-type"))
	}
}

// TestEveryFormatByName: a format asked for by name, as PasarGuard serves it.
func TestEveryFormatByName(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()
	w.setHost(w.hostID(2, "🇩🇪 DE-2"), false, ptr("Fast"), nil)
	for _, part := range []string{"links", "links_base64", "xray", "sing_box", "clash", "clash_meta"} {
		response, body := w.get("/s/"+token+"/"+part, "curl/8")
		shown := body
		if part == "links" || part == "links_base64" {
			shown = strings.Join(names(t, body), ",")
		}
		if response.StatusCode != 200 || !strings.Contains(shown, "Fast") {
			t.Fatalf("%s: %d %.200s", part, response.StatusCode, shown)
		}
	}
	if response, _ := w.get("/s/"+token+"/nonsense", "curl/8"); response.StatusCode != 404 {
		t.Fatal("a part PasarGuard has not is not found")
	}
}

func TestSingBoxAndClashApps(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()
	w.setHost(w.hostID(2, "🇩🇪 DE-2"), false, ptr("Fast"), ptr(0))

	_, body := w.get("/s/"+token, "HiddifyNext/2.5.7")
	var profile struct {
		Outbounds []struct {
			Tag       string   `json:"tag"`
			Outbounds []string `json:"outbounds"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(body), &profile); err != nil {
		t.Fatalf("not sing-box: %v", err)
	}
	if profile.Outbounds[0].Tag != "Select" || profile.Outbounds[0].Outbounds[1] != "Fast" {
		t.Fatalf("selector %+v", profile.Outbounds[0])
	}

	_, clash := w.get("/s/"+token, "ClashMetaForAndroid/2.11.0")
	if !strings.Contains(clash, `name: "Fast"`) || !strings.Contains(clash, "proxy-groups") {
		t.Fatalf("clash %s", clash)
	}
}

func TestAResellersPanel(t *testing.T) {
	w := newWorld(t)
	w.panel.Mu.Lock()
	w.panel.Reseller = true
	w.panel.Limited = true
	w.panel.Mu.Unlock()
	token, _ := w.customer()

	response, body := w.get("/s/"+token, oldV2rayNG)

	if response.StatusCode != 200 || len(names(t, body)) != 2 {
		t.Fatalf("status %d names %v", response.StatusCode, names(t, body))
	}
	probe := w.panel.User("skprobe_g2")
	if probe == nil || probe.DataLimit != gb || probe.Expire == nil {
		t.Fatalf("probe %+v; want the least a limited account may make", probe)
	}
}

func TestLinksNotServed(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()

	for _, path := range []string{"/s/short", "/s/" + strings.Repeat("x", 30), "/s/" + token + "/nope"} {
		if response, _ := w.get(path, oldV2rayNG); response.StatusCode != 404 {
			t.Errorf("%s: %d", path, response.StatusCode)
		}
	}
	if _, err := w.s.Pool.Exec(context.Background(), `update subscriptions set status = 'deleted' where access_token = $1`, token); err != nil {
		t.Fatal(err)
	}
	if response, _ := w.get("/s/"+token, oldV2rayNG); response.StatusCode != 404 {
		t.Fatalf("a deleted subscription's link: %d", response.StatusCode)
	}
}

func TestThePageIsTheShops(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()

	_, page := w.get("/s/"+token, "Mozilla/5.0", "accept", "text/html")
	_, info := w.get("/s/"+token+"/info", oldV2rayNG, "X-Forwarded-For", "192.0.2.42")
	if w.nodeClient != "192.0.2.42" {
		t.Fatalf("Express saw %q", w.nodeClient)
	}
	if page != "from node" || info != "from node" || w.nodeHit != "/s/"+token+"/info" {
		t.Fatalf("page %q info %q hit %q", page, info, w.nodeHit)
	}
}

func TestTooManyRequests(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()
	handler := &Handler{Store: w.s, Catalog: w.catalog, AppURL: w.node.URL, PublicURL: "https://shop.test", Limit: 2}
	server := httptest.NewServer(handler)
	defer server.Close()
	var last int
	for range 3 {
		response, err := http.Get(server.URL + "/s/" + token)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		last = response.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("third request: %d", last)
	}
	// Many customers share one address on mobile networks: another link from it is still served.
	other, _ := w.customer()
	response, err := http.Get(server.URL + "/s/" + other)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("another link from the same address: %d", response.StatusCode)
	}
}

func TestHeadAsksOnlyForHeaders(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()
	response, err := http.Head(w.server.URL + "/s/" + token)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 || response.Header.Get("subscription-userinfo") == "" {
		t.Fatalf("status %d headers %v", response.StatusCode, response.Header)
	}
	w.panel.Mu.Lock()
	head, get := w.panel.Calls["HEAD /sub/cust"+username], w.panel.Calls["GET /sub/cust"+username]
	w.panel.Mu.Unlock()
	if head != 1 || get != 0 {
		t.Fatalf("the panel is asked with HEAD, as PasarGuard answers it: HEAD %d, GET %d", head, get)
	}
}

func TestHeaderLinesInTheBody(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()
	w.panel.Mu.Lock()
	w.panel.HeaderLines = true
	w.panel.Mu.Unlock()
	w.setHost(w.hostID(2, "🇩🇪 DE-2"), false, ptr("Fast"), nil)

	_, body := w.get("/s/"+token, oldV2rayNG)

	decoded, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		t.Fatalf("not base64: %s", body)
	}
	lines := strings.Split(string(decoded), "\n")
	if len(lines) != 5 || lines[0] != "#profile-title: base64:RmFrZQ==" || lines[2] != "#profile-web-page-url: https://shop.test/s/"+token {
		t.Fatalf("lines %q", lines)
	}
	if configs.FingerprintOfLink(lines[4]).Name != "Fast" {
		t.Fatalf("the links are still shaped: %q", lines[3:])
	}
}

// ---------------------------------------------- when the panel changes its hosts

func TestRenamedHostKeepsItsPicks(t *testing.T) {
	w := newWorld(t)
	testdb.SetSources(t, w.s, w.group, testdb.Source{PanelID: w.panelID, PanelGroupID: 2, AllHosts: false})
	token, _ := w.customer()
	w.setHost(w.hostID(2, "🇩🇪 DE-2"), true, ptr("Fast"), ptr(0))
	if _, body := w.get("/s/"+token, oldV2rayNG); strings.Join(names(t, body), ",") != "Fast" {
		t.Fatalf("names %v", names(t, body))
	}

	w.panel.Mu.Lock()
	w.panel.Hosts[1].Remark = "🇩🇪 DE-02 [{PROTOCOL}]"
	w.panel.Mu.Unlock()
	w.catalog.Forget()

	if _, body := w.get("/s/"+token, oldV2rayNG); strings.Join(names(t, body), ",") != "Fast" {
		t.Fatalf("after the rename: %v", names(t, body))
	}
	row := testdb.Row(t, w.s, `select host_id, fp_name from group_hosts where group_id = $1 and selected`, w.group)
	if row["host_id"] != w.hostID(2, "🇩🇪 DE-02") || row["fp_name"] != "🇩🇪 DE-02 [vmess]" {
		t.Fatalf("saved under its new id: %v", row)
	}
}

func TestDeletedHostLeavesItsSiblingsAlone(t *testing.T) {
	w := newWorld(t)
	w.panel.Mu.Lock()
	w.panel.Hosts = append(w.panel.Hosts, fakepanel.Host{ID: 4, Remark: "🇩🇪 DE-3", Inbound: "vless-ws", Address: "de3.example.com", Port: 443, Priority: 4})
	w.panel.Mu.Unlock()
	testdb.SetSources(t, w.s, w.group, testdb.Source{PanelID: w.panelID, PanelGroupID: 2, AllHosts: false})
	token, _ := w.customer()
	w.setHost(w.hostID(2, "🇩🇪 DE-3"), true, ptr("Three"), nil)
	if _, body := w.get("/s/"+token, oldV2rayNG); strings.Join(names(t, body), ",") != "Three" {
		t.Fatalf("names %v", names(t, body))
	}

	w.panel.Mu.Lock()
	w.panel.Hosts = w.panel.Hosts[:3]
	w.panel.Mu.Unlock()
	w.catalog.Forget()

	if _, body := w.get("/s/"+token, oldV2rayNG); len(names(t, body)) != 0 {
		t.Fatalf("DE-1, a vless host like it, is not given in its place: %v", names(t, body))
	}

	w.panel.Mu.Lock()
	w.panel.Hosts = append(w.panel.Hosts, fakepanel.Host{ID: 4, Remark: "🇩🇪 DE-3", Inbound: "vless-ws", Address: "de3.example.com", Port: 443, Priority: 4})
	w.panel.Mu.Unlock()
	w.catalog.Forget()
	if _, body := w.get("/s/"+token, oldV2rayNG); strings.Join(names(t, body), ",") != "Three" {
		t.Fatalf("back again, with its settings: %v", names(t, body))
	}
}

// ----------------------------------------- what reaches and leaves a panel

func TestHeadersReachingAndLeavingThePanel(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()

	response, _ := w.get("/s/"+token, oldV2rayNG, "x-hwid", "device-1", "cookie", "secret=1")

	w.panel.Mu.Lock()
	asked := w.panel.SubRequests["cust"+username]
	w.panel.Mu.Unlock()
	if asked.Header.Get("user-agent") != oldV2rayNG || asked.Header.Get("x-hwid") != "device-1" {
		t.Fatalf("the app's name and device id reach the panel: %v", asked.Header)
	}
	if asked.Header.Get("cookie") != "" {
		t.Fatal("cookies do not")
	}
	if response.Header.Get("x-powered-by-panel") != "pasarguard" {
		t.Fatal("the panel's own headers (its admin's for apps among them) come back, as PasarGuard sent them")
	}
	if response.Header.Get("profile-web-page-url") != "https://shop.test/s/"+token {
		t.Fatalf("the shop's link, not the panel's: %q", response.Header.Get("profile-web-page-url"))
	}
}

func TestUsageHistoryComesFromThePanel(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()

	response, body := w.get("/s/"+token+"/usage?period=day", oldV2rayNG)

	if response.StatusCode != 200 || !strings.Contains(body, `"query":"period=day"`) {
		t.Fatalf("status %d body %s", response.StatusCode, body)
	}
}

func TestWithoutGroupsTheAnswerIsPassedOnAsItIs(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()
	if _, err := w.s.Pool.Exec(context.Background(), `delete from subscription_groups`); err != nil {
		t.Fatal(err)
	}

	_, body := w.get("/s/"+token, oldV2rayNG)

	request, _ := http.NewRequest(http.MethodGet, w.panel.URL()+"/sub/cust"+username, nil)
	request.Header.Set("user-agent", oldV2rayNG)
	direct, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(direct.Body)
	direct.Body.Close()
	if body != string(raw) {
		t.Fatalf("not byte for byte:\n%s\n%s", body, raw)
	}
}

// --------------------------------------------------------- groups in order

func TestTwoGroupsInTheirOrderAndReorderingNeverBreaksTheLink(t *testing.T) {
	w := newWorld(t)
	nl := testdb.Group(t, w.s, "Netherlands", testdb.Source{PanelID: w.panelID, PanelGroupID: 7, AllHosts: true})
	token, username := w.customer(2, 7)
	if _, err := w.s.Pool.Exec(context.Background(), `insert into subscription_groups (subscription_id, group_id)
		select id, $2 from subscriptions where access_token = $1`, token, nl); err != nil {
		t.Fatal(err)
	}
	order := func(first, second string) {
		t.Helper()
		if _, err := w.s.Pool.Exec(context.Background(), `update groups set sort_order = case id when $1::uuid then 0 else 1 end where id in ($1, $2)`, first, second); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"🇩🇪 DE-1 " + username, "🇩🇪 DE-2 [vmess]", "🇳🇱 NL 53687091200B"}

	order(w.group, nl)
	if _, body := w.get("/s/"+token, oldV2rayNG); strings.Join(names(t, body), ",") != strings.Join(want, ",") {
		t.Fatalf("Germany first: %v", names(t, body))
	}
	order(nl, w.group)
	if _, body := w.get("/s/"+token, oldV2rayNG); strings.Join(names(t, body), ",") != strings.Join([]string{want[2], want[0], want[1]}, ",") {
		t.Fatalf("Netherlands first: %v", names(t, body))
	}

	de1, de2 := w.hostID(2, "🇩🇪 DE-1"), w.hostID(2, "🇩🇪 DE-2")
	for i, places := range [][2]int{{1, 0}, {0, 1}, {1, 0}} {
		w.setHost(de1, true, nil, ptr(places[0]))
		w.setHost(de2, true, nil, ptr(places[1]))
		response, body := w.get("/s/"+token, oldV2rayNG)
		if response.StatusCode != 200 || len(names(t, body)) != 3 {
			t.Fatalf("round %d: status %d, %v: the link never breaks", i, response.StatusCode, names(t, body))
		}
		first := names(t, body)[1]
		if (places[0] == 0) != strings.HasPrefix(first, "🇩🇪 DE-1") {
			t.Fatalf("round %d: %v", i, names(t, body))
		}
	}
}

// --------------------------------------------------------------- two panels

func TestTwoPanelsOneListAndTheWholeVolume(t *testing.T) {
	w := newWorld(t)
	other := fakepanel.New()
	t.Cleanup(other.Close)
	otherID := testdb.Panel(t, w.s, "Other", other.URL())
	testdb.SetSources(t, w.s, w.group, testdb.Source{PanelID: w.panelID, PanelGroupID: 2, AllHosts: true}, testdb.Source{PanelID: otherID, PanelGroupID: 7, AllHosts: true})
	token, username := w.customer()
	ctx := context.Background()
	other.Mu.Lock()
	other.Users[username] = &fakepanel.User{ID: 5, Username: username, Status: "active", DataLimit: 40 * gb, Used: 10 * gb, GroupIDs: []int64{7}, Token: "b" + username}
	other.Mu.Unlock()
	if _, err := w.s.Pool.Exec(ctx, `insert into subscription_panels (subscription_id, panel_id, panel_user_id, panel_subscription_url)
		select id, $2, 5, $3 from subscriptions where access_token = $1`, token, otherID, other.URL()+"/sub/b"+username); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.Pool.Exec(ctx, `update subscriptions set used_bytes = $2 where access_token = $1`, token, 12*gb); err != nil {
		t.Fatal(err)
	}

	response, body := w.get("/s/"+token, oldV2rayNG)

	if got := names(t, body); len(got) != 3 || !strings.HasPrefix(got[2], "🇳🇱 NL") {
		t.Fatalf("both panels' configs in one list: %v", got)
	}
	if got := response.Header.Get("subscription-userinfo"); !strings.Contains(got, "download=12884901888") || !strings.Contains(got, "total=53687091200") {
		t.Fatalf("the whole volume, not one panel's share: %q", got)
	}

	// Different automatic rules on each panel should not drop either one.
	w.panel.Mu.Lock()
	w.panel.CustomJSON = true
	w.panel.Mu.Unlock()
	response, body = w.get("/s/"+token, "v2rayNG/1.9.45")
	if response.StatusCode != 200 || configs.Count(body) != 3 || configs.Detect(body) != configs.XrayJSON {
		t.Fatalf("mixed defaults: %d %s", response.StatusCode, body)
	}
	w.panel.Mu.Lock()
	w.panel.CustomJSON = false
	w.panel.Mu.Unlock()
	other.Mu.Lock()
	other.CustomJSON = true
	other.Mu.Unlock()
	response, body = w.get("/s/"+token, "Happ/1.70")
	if response.StatusCode != 200 || configs.Count(body) != 3 || configs.Detect(body) != configs.Links {
		t.Fatalf("links as primary: %d %s", response.StatusCode, body)
	}
	other.Mu.Lock()
	other.CustomJSON = false
	other.Mu.Unlock()

	other.Mu.Lock()
	other.Server.CloseClientConnections()
	other.Mu.Unlock()
	other.Close()
	response, body = w.get("/s/"+token, oldV2rayNG)
	// One panel not answering: its configs as it gave them a moment ago.
	if response.StatusCode != 200 || len(names(t, body)) != 3 {
		t.Fatalf("one panel not answering: status %d, %v", response.StatusCode, names(t, body))
	}
}

// ------------------------------------------------- subscription domains

func TestLinksOnTheShopsSubscriptionDomain(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()
	if _, err := w.s.Pool.Exec(context.Background(), `insert into subscription_domains (domain, is_primary) values ('sub.shop.test', true), ('old.shop.test', false)`); err != nil {
		t.Fatal(err)
	}

	response, _ := w.get("/s/"+token, oldV2rayNG)
	if got := response.Header.Get("profile-web-page-url"); got != "https://sub.shop.test/s/"+token {
		t.Fatalf("the customer's page is on the subscription domain: %q", got)
	}

	ask := func(domain string) int {
		recorder := httptest.NewRecorder()
		handler := &Handler{Store: w.s, Catalog: w.catalog}
		handler.ServeTLSAsk(recorder, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain="+domain, nil))
		return recorder.Code
	}
	if ask("sub.shop.test") != 200 || ask("OLD.shop.test.") != 200 {
		t.Fatal("a certificate may be taken for each subscription domain")
	}
	if ask("evil.test") != 404 || ask("") != 400 {
		t.Fatal("and for no other name")
	}
	if _, err := w.s.Pool.Exec(context.Background(), `update panels set subscription_base_url = 'https://panel-sub.test/' where id = $1`, w.panelID); err != nil {
		t.Fatal(err)
	}
	if ask("panel-sub.test") != 200 {
		t.Fatal("a panel's own subscription domain is one too")
	}

	_, body := w.get("/s/_check", "curl/8")
	if body != CheckAnswer {
		t.Fatalf("the staff page's check: %q", body)
	}
}

// ------------------------------------------------------------ the catalog

func TestTheCatalogNeverMakesALinkWait(t *testing.T) {
	w := newWorld(t)
	at := time.Now()
	w.catalog.Now = func() time.Time { return at }
	p, err := w.s.FindPanel(context.Background(), w.panelID)
	if err != nil {
		t.Fatal(err)
	}
	first, ok := w.catalog.Cached(context.Background(), p, 2)
	if !ok || len(first) != 2 {
		t.Fatalf("read when nothing is known: %v %v", ok, first)
	}

	// Two minutes on, the panel down: what is known is given at once.
	at = at.Add(2 * time.Minute)
	w.panel.Mu.Lock()
	w.panel.Down = true
	w.panel.Mu.Unlock()
	started := time.Now()
	again, ok := w.catalog.Cached(context.Background(), p, 2)
	if !ok || len(again) != 2 || time.Since(started) > time.Second {
		t.Fatalf("an older answer is given without waiting: %v %v %v", ok, len(again), time.Since(started))
	}
}

func TestKeepKnowsEveryPanelGroupInUse(t *testing.T) {
	w := newWorld(t)
	used, err := w.s.UsedPanelGroups(context.Background())
	if err != nil || len(used) != 1 || used[0].Panel.ID != w.panelID || used[0].PanelGroupID != 2 {
		t.Fatalf("in use: %v %v", used, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.catalog.Keep(ctx, w.s.UsedPanelGroups, time.Hour)
		close(done)
	}()
	// One round: the shop's own user's subscription read.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		w.panel.Mu.Lock()
		probe := w.panel.Users["skprobe_g2"]
		read := probe != nil && w.panel.SubRequests[probe.Token] != nil
		w.panel.Mu.Unlock()
		if read {
			break
		}
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	w.panel.Mu.Lock()
	w.panel.Down = true
	w.panel.Mu.Unlock()
	if hosts, ok := w.catalog.Cached(context.Background(), used[0].Panel, 2); !ok || len(hosts) != 2 {
		t.Fatalf("known before any link asks: %v %v", ok, hosts)
	}
}

// TestHostsOfTwoPanelsMixed: in one group, a host of one panel between two
// of another: the link gives them in exactly that order.
func TestHostsOfTwoPanelsMixed(t *testing.T) {
	w := newWorld(t)
	other := fakepanel.New()
	t.Cleanup(other.Close)
	otherID := testdb.Panel(t, w.s, "Other", other.URL())
	testdb.SetSources(t, w.s, w.group, testdb.Source{PanelID: w.panelID, PanelGroupID: 2, AllHosts: true}, testdb.Source{PanelID: otherID, PanelGroupID: 7, AllHosts: true})
	token, username := w.customer()
	ctx := context.Background()
	other.Mu.Lock()
	other.Users[username] = &fakepanel.User{ID: 5, Username: username, Status: "active", DataLimit: 40 * gb, GroupIDs: []int64{7}, Token: "b" + username}
	other.Mu.Unlock()
	if _, err := w.s.Pool.Exec(ctx, `insert into subscription_panels (subscription_id, panel_id, panel_user_id, panel_subscription_url)
		select id, $2, 5, $3 from subscriptions where access_token = $1`, token, otherID, other.URL()+"/sub/b"+username); err != nil {
		t.Fatal(err)
	}
	p, err := w.s.FindPanel(ctx, otherID)
	if err != nil {
		t.Fatal(err)
	}
	nlHosts, err := w.catalog.Read(ctx, p, 7)
	if err != nil || len(nlHosts) != 1 {
		t.Fatalf("NL: %v %v", nlHosts, err)
	}
	place := func(panelID, hostID string, at int) {
		if _, err := w.s.Pool.Exec(ctx, `insert into group_hosts (group_id, panel_id, host_id, sort_order) values ($1, $2, $3, $4)
			on conflict (group_id, panel_id, host_id) do update set sort_order = excluded.sort_order`, w.group, panelID, hostID, at); err != nil {
			t.Fatal(err)
		}
	}
	place(w.panelID, w.hostID(2, "🇩🇪 DE-2"), 0)
	place(otherID, nlHosts[0].ID, 1)
	place(w.panelID, w.hostID(2, "🇩🇪 DE-1"), 2)
	w.catalog.Forget()

	_, body := w.get("/s/"+token, oldV2rayNG)
	if got := names(t, body); len(got) != 3 || !strings.Contains(got[0], "DE-2") || !strings.Contains(got[1], "NL") || !strings.Contains(got[2], "DE-1") {
		t.Fatalf("in the order placed: %v", got)
	}
}

// TestAPanelDownGivesItsLastAnswer: the panel's link fails for a moment;
// the customer gets the configs it gave a moment ago, not nothing.
func TestAPanelDownGivesItsLastAnswer(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()
	if _, body := w.get("/s/"+token, oldV2rayNG); len(names(t, body)) != 2 {
		t.Fatalf("first: %v", names(t, body))
	}
	if _, body := w.get("/s/"+token+"/links", "Mozilla/5.0"); len(names(t, body)) != 2 {
		t.Fatalf("the page's: %v", names(t, body))
	}
	w.panel.Mu.Lock()
	w.panel.SubDown = true
	w.panel.Mu.Unlock()

	response, body := w.get("/s/"+token, oldV2rayNG)
	if response.StatusCode != 200 || strings.Join(names(t, body), ",") != "🇩🇪 DE-1 "+username+",🇩🇪 DE-2 [vmess]" {
		t.Fatalf("the app: %d %v", response.StatusCode, names(t, body))
	}
	if _, body := w.get("/s/"+token+"/links", "Mozilla/5.0"); len(names(t, body)) != 2 {
		t.Fatalf("the page: %v", names(t, body))
	}
}

func TestShopLinkRecoversAfterRotationAndLegacySync(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()
	ctx := context.Background()
	for i, broken := range []string{w.panel.URL() + "/", w.panel.URL() + "/sub/dead", ""} {
		if _, err := w.s.Pool.Exec(ctx, `update subscription_panels set panel_subscription_url = nullif($1, '')`, broken); err != nil {
			t.Fatal(err)
		}
		part := []string{"", "/links", "/xray"}[i]
		response, body := w.get("/s/"+token+part, oldV2rayNG)
		if response.StatusCode != 200 || configs.Count(body) != 2 {
			t.Fatalf("%s: %d %s", part, response.StatusCode, body)
		}
		row := testdb.Row(t, w.s, `select s.panel_subscription_url as main, m.panel_subscription_url as member
			from subscriptions s join subscription_panels m on m.subscription_id=s.id where s.access_token=$1`, token)
		if row["member"] != w.panel.URL()+"/sub/cust"+username || row["main"] != row["member"] {
			t.Fatal(row)
		}
	}
}

func TestStaleRepairDoesNotUndoRotation(t *testing.T) {
	w := newWorld(t)
	token, _ := w.customer()
	ctx := context.Background()
	sub, err := w.s.SubscriptionByToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.Pool.Exec(ctx, `update subscription_panels set panel_subscription_url = 'https://shop.test/new'`); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.s.RepairLink(ctx, sub.ID, token, sub.Panels[0], "https://shop.test/older"); err != nil || ok {
		t.Fatalf("stale repair: %v %v", ok, err)
	}
}

func TestNoCrossDeviceOrRevokedCache(t *testing.T) {
	status := 200
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		if status == 200 {
			_, _ = io.WriteString(w, "vless://u@a#ok")
		}
	}))
	defer server.Close()
	h := &Handler{}
	h.setup()
	p := store.LinkPanel{PanelID: "one", URL: server.URL + "/sub/x"}
	ask := func(device string, code int) {
		t.Helper()
		req := httptest.NewRequest("GET", "/s/pub", nil)
		req.Header.Set("X-HWID", device)
		a := h.fetch(req.Context(), req, p, "", "")
		if a == nil || a.response.StatusCode != code {
			t.Fatalf("device %s: %+v, want %d", device, a, code)
		}
	}
	ask("a", 200)
	status = 503
	ask("a", 200)
	ask("b", 503)
	status = 403
	ask("a", 403)
	status = 503
	ask("a", 503)
}

func TestRawAppliesSelection(t *testing.T) {
	w := newWorld(t)
	token, username := w.customer()
	testdb.SetSources(t, w.s, w.group, testdb.Source{PanelID: w.panelID, PanelGroupID: 2})
	w.setHost(w.hostID(2, "🇩🇪 DE-1"), true, ptr("Selected"), nil)
	sub, err := w.s.SubscriptionByToken(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{Store: w.s, Catalog: w.catalog}
	h.setup()
	_, text := w.get("/s/"+token+"/links", oldV2rayNG)
	if !strings.Contains(text, "Selected") {
		t.Fatal(text)
	}
	body, _ := json.Marshal(map[string]any{"body": map[string]any{"links": []string{
		"vless://u@de.example.com:443?type=ws#🇩🇪 DE-1 " + username,
		"trojan://u@other.example.com:443#unrelated",
	}}})
	result, ok := h.rawProfile(context.Background(), sub, []string{string(body)}, []string{w.panelID}, "https://shop.test/s/"+token, "")
	if !ok || strings.Contains(result, "unrelated") || !strings.Contains(result, "Selected") {
		t.Fatal(result)
	}
}
