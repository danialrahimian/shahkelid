// Package link serves the customer's subscription link, GET|HEAD /s/{token}.
//
// The VPN app (v2rayNG, Hiddify, Streisand…) fetches it every few hours.
// The request goes to each of the subscription's panels' own links at once,
// and their answers come back as one, shaped by the customer's groups
// (package configs), so:
//
//   - the panels' addresses are never given to customers;
//   - a subscription on several panels has one link;
//   - a subscription can move panels without its link changing;
//   - revoking a link here stops it, whatever the panels do.
//
// Apps built on Xray-core are given full Xray configs where they read them
// (see apps.go). The headers apps read (usage, title, update interval…) are
// the panel's, as PasarGuard writes them, with the shop's own link and,
// for several panels, the whole volume. Nothing that names a panel is
// passed on.
//
// Opened in a browser, the link is the shop's subscription page; it and
// what it reads from the shop's records (/info, /apps) are the Node app's,
// passed to it as they came.
package link

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/danialrahimian/shahkelid/panel/internal/configs"
	"github.com/danialrahimian/shahkelid/panel/internal/pasarguard"
	"github.com/danialrahimian/shahkelid/panel/internal/store"
)

// Handler serves /s/{token}.
type Handler struct {
	Store   *store.Store
	Catalog *Catalog
	// AppURL is the Node app, which serves the page, /info and /apps.
	AppURL string
	// PublicURL makes the shop's link when a panel names no subscription domain.
	PublicURL string
	// HTTP asks the panels' links; nil: a client with a twenty-second timeout.
	HTTP *http.Client
	// Limit is how many requests one address may make a minute for one
	// link (0: 120). An address may ask for ten times that across links:
	// mobile carriers put many customers behind one address.
	Limit int
	Now   func() time.Time
	Log   *slog.Logger

	once    sync.Once
	proxy   *httputil.ReverseProxy
	limiter *limiter
	shared  *limiter
	recall  *recall

	domainMu sync.Mutex
	domain   string
	domainAt time.Time
}

// CheckAnswer is what /s/_check answers: the staff page's check that a
// subscription domain reaches this server (the Node app's domains.ts).
const CheckAnswer = "shah-kelid subscription link"

var token = regexp.MustCompile(`^[A-Za-z0-9_-]{20,64}$`)

// forwarded are the request headers a panel reads: to recognise a device
// (for the device limit) and to choose a format.
var forwarded = []string{"user-agent", "accept", "x-hwid", "x-device-os", "x-ver-os", "x-device-model"}

// notPassed are a panel's answer headers that are its connection's, not the
// subscription's: every other header (the panel's own and the ones its
// admin adds for apps, such as routing or Happ's) reaches the app as
// PasarGuard sent it.
var notPassed = map[string]bool{
	"connection": true, "keep-alive": true, "transfer-encoding": true, "te": true, "trailer": true, "upgrade": true,
	"proxy-authenticate": true, "proxy-connection": true, "content-length": true, "content-encoding": true,
	"etag": true, "last-modified": true, "expires": true, "location": true, "content-md5": true, "digest": true,
	"date": true, "server": true, "set-cookie": true, "alt-svc": true, "strict-transport-security": true, "via": true,
}

func (h *Handler) setup() {
	h.once.Do(func() {
		if h.HTTP == nil {
			h.HTTP = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		}
		if h.Now == nil {
			h.Now = time.Now
		}
		if h.Log == nil {
			h.Log = slog.Default()
		}
		if h.Limit <= 0 {
			h.Limit = 120
		}
		h.limiter = newLimiter(h.Limit, time.Minute, h.Now)
		h.shared = newLimiter(10*h.Limit, time.Minute, h.Now)
		h.recall = newRecall(64<<20, time.Hour, h.Now)
		if target, err := url.Parse(h.AppURL); err == nil && target.Host != "" {
			// Express trusts one hop. Appending Caddy's IP would put every
			// browser in a single rate-limit bucket. Caddy sets the client IP.
			h.proxy = &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.Host = pr.In.Host
				if pr.In.Header.Get("X-Forwarded-For") != "" {
					pr.Out.Header.Set("X-Forwarded-For", clientAddress(pr.In))
				}
				if pr.In.Header.Get("X-Forwarded-Proto") == "https" {
					pr.Out.Header.Set("X-Forwarded-Proto", "https")
				}
			}}
		}
	})
}

func notFound(w http.ResponseWriter) {
	w.Header().Set("content-type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "Not found")
}

// ServeHTTP serves /s/{token} and /s/{token}/{part}.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.setup()
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	segments := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/s/"), "/"), "/")
	if len(segments) == 1 && segments[0] == "_check" {
		w.Header().Set("cache-control", "no-store")
		_, _ = io.WriteString(w, CheckAnswer)
		return
	}
	// Apps read status codes, not JSON: answered in plain text.
	address := clientAddress(r)
	if !h.shared.allow(address) || !h.limiter.allow(address+" "+segments[0]) {
		w.Header().Set("retry-after", "60")
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	}
	if len(segments) > 2 || !token.MatchString(segments[0]) || (len(segments) == 2 && !routes[segments[1]]) {
		notFound(w)
		return
	}
	part := ""
	if len(segments) == 2 {
		part = segments[1]
	}

	ctx := r.Context()
	sub, err := h.Store.SubscriptionByToken(ctx, segments[0])
	if errors.Is(err, store.ErrNotFound) || (err == nil && len(sub.Panels) == 0) {
		notFound(w)
		return
	}
	if err != nil {
		h.Log.Error("reading a subscription for its link", "err", err)
		http.Error(w, "The service is temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	// The page and what it reads about the account: the shop's, from the Node app.
	if part == "info" || part == "apps" || (part == "" && r.Method == http.MethodGet && wantsPage(r.Header.Get("accept"))) {
		if h.proxy == nil {
			http.Error(w, "The service is temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		h.proxy.ServeHTTP(w, r)
		return
	}

	h.serveConfigs(ctx, w, r, sub, segments[0], part)
}

// ours is the customer's link: on the panel's own subscription domain when
// it names one, else on the shop's subscription domain, else on the site.
func (h *Handler) ours(ctx context.Context, token string, sub store.LinkSubscription) string {
	base := h.PublicURL
	if domain := h.subscriptionDomain(ctx); domain != "" {
		base = "https://" + domain
	}
	if sub.SubscriptionBaseURL != nil && *sub.SubscriptionBaseURL != "" {
		base = strings.TrimRight(*sub.SubscriptionBaseURL, "/")
	}
	return base + "/s/" + token
}

// subscriptionDomain is the shop's primary subscription domain, read at
// most every half minute; when it cannot be read, the last one known.
func (h *Handler) subscriptionDomain(ctx context.Context) string {
	h.domainMu.Lock()
	defer h.domainMu.Unlock()
	if !h.domainAt.IsZero() && h.Now().Sub(h.domainAt) < 30*time.Second {
		return h.domain
	}
	domain, err := h.Store.PrimarySubscriptionDomain(ctx)
	if err != nil {
		h.Log.Warn("reading the subscription domain", "err", err)
		return h.domain
	}
	h.domain, h.domainAt = domain, h.Now()
	return domain
}

// ServeTLSAsk answers the web server's question before it takes a
// certificate for a name it was asked for (Caddy's on-demand TLS "ask"):
// yes, 200, only for a subscription domain. It is reached from inside only:
// the web server passes on /s/… alone.
func (h *Handler) ServeTLSAsk(w http.ResponseWriter, r *http.Request) {
	h.setup()
	host := strings.TrimSuffix(strings.ToLower(r.URL.Query().Get("domain")), ".")
	if host == "" {
		http.Error(w, "no domain", http.StatusBadRequest)
		return
	}
	ok, err := h.Store.ServesLinksOn(r.Context(), host)
	if err != nil {
		h.Log.Error("asking whether a domain serves links", "err", err)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		http.Error(w, "not a subscription domain", http.StatusNotFound)
		return
	}
	_, _ = io.WriteString(w, "ok")
}

type answer struct {
	panel    store.LinkPanel
	response *http.Response
	body     []byte
}

// Ask each panel independently. A stale token can be repaired immediately
// without waiting for the next fleet sync. Never retry a device refusal.
func (h *Handler) ask(ctx context.Context, r *http.Request, sub store.LinkSubscription, token, suffix string) []answer {
	answers := make([]answer, len(sub.Panels))
	var wg sync.WaitGroup
	for i, p := range sub.Panels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			get := func() *answer {
				if suffix == "/links" || suffix == "/links_base64" {
					return h.linksOf(ctx, r, p, suffix)
				}
				a := h.fetch(ctx, r, p, suffix, "")
				if a != nil && a.response.StatusCode == 405 && r.Method == http.MethodHead && suffix == "" {
					fallback := r.Clone(ctx)
					fallback.Method = http.MethodGet
					a = h.fetch(ctx, fallback, p, suffix, "")
				}
				return a
			}
			var a *answer
			_, invalid := pasarguard.SubscriptionTarget(p.URL, "", "")
			broken := invalid != nil || strings.TrimRight(p.URL, "/") == strings.TrimRight(p.BaseURL, "/")
			if !broken {
				a = get()
			}
			if broken || (a != nil && (a.response.StatusCode == 404 || a.response.StatusCode == 410)) {
				if fresh := h.repair(ctx, sub, token, p); fresh != "" {
					p.URL = fresh
					a = get()
				}
			}
			if a != nil {
				answers[i] = *a
			}
		}()
	}
	wg.Wait()
	return answers
}

func (h *Handler) repair(ctx context.Context, sub store.LinkSubscription, token string, p store.LinkPanel) string {
	if p.UserID == nil || h.Catalog == nil || h.Catalog.Panels == nil {
		return ""
	}
	row, err := h.Store.FindPanel(ctx, p.PanelID)
	if err != nil {
		return ""
	}
	client, err := h.Catalog.Panels(row)
	if err != nil {
		return ""
	}
	user, err := client.FindUser(ctx, sub.Username)
	if err != nil || user == nil || user.ID != *p.UserID || user.Username != sub.Username || user.SubscriptionURL == p.URL {
		return ""
	}
	if ok, err := h.Store.RepairLink(ctx, sub.ID, token, p, user.SubscriptionURL); err != nil || !ok {
		return ""
	}
	return user.SubscriptionURL
}

// fetch asks one panel's link once, with the app's headers; userAgent, if
// given, in place of the app's.
func (h *Handler) fetch(ctx context.Context, r *http.Request, p store.LinkPanel, suffix, userAgent string) *answer {
	target, err := pasarguard.SubscriptionTarget(p.URL, suffix, r.URL.RawQuery)
	if err != nil {
		return nil
	}
	// PasarGuard answers HEAD on the link itself only; a part is asked with GET.
	method := http.MethodGet
	if r.Method == http.MethodHead && suffix == "" && userAgent == "" {
		method = http.MethodHead
	}
	request, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil
	}
	for _, name := range forwarded {
		if value := r.Header.Get(name); value != "" {
			request.Header.Set(name, value)
		}
	}
	if userAgent != "" {
		request.Header.Set("user-agent", userAgent)
		request.Header.Del("accept")
	}
	// A cached answer is valid only for the same shop token, panel, status,
	// format and device. Never mix the panel's HWID decisions.
	key := strings.Join([]string{p.PanelID, p.Status, method, r.URL.Path, target}, "\x00")
	for _, name := range forwarded {
		key += "\x00" + request.Header.Get(name)
	}
	a, err := h.do(request, p)
	switch {
	case err == nil && a.response.StatusCode < 500:
		if method == http.MethodGet {
			if a.response.StatusCode == 200 && len(a.body) > 0 {
				h.recall.put(key, a)
			} else {
				h.recall.forget(key)
			}
		}
		return a
	case err != nil:
		h.Log.Warn("subscription link: a panel did not answer", "panel", p.PanelID)
	default:
		h.Log.Warn("subscription link: a panel failed", "panel", p.PanelID, "status", a.response.StatusCode)
	}
	// The panel slow or down: the answer it gave a moment ago, if any.
	if m, ok := h.recall.get(key); ok {
		return &answer{panel: p, response: &http.Response{StatusCode: m.status, Header: m.header.Clone()}, body: m.body}
	}
	if err != nil {
		return nil
	}
	return a
}

func (h *Handler) do(request *http.Request, p store.LinkPanel) (*answer, error) {
	response, err := h.HTTP.Do(request)
	if err != nil {
		return nil, err
	}
	const maxBody = 32 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody || response.StatusCode >= 300 && response.StatusCode < 400 ||
		response.StatusCode > 200 && response.StatusCode < 300 || (response.StatusCode == 200 && (strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/html") || strings.HasPrefix(strings.TrimSpace(string(body)), "<"))) {
		return nil, errors.New("invalid subscription response")
	}
	return &answer{panel: p, response: response, body: body}, nil
}

// Prefer the requested format. Most updates need only one request.
// Fallbacks share a deadline and stop on a refusal, including HWID limits.
func (h *Handler) linksOf(ctx context.Context, r *http.Request, p store.LinkPanel, suffix string) *answer {
	other := "/links_base64"
	if suffix == other {
		other = "/links"
	}
	var last *answer
	for _, try := range []struct{ suffix, agent string }{{suffix, ""}, {other, ""}, {"", "v2rayNG/1.8.0"}, {"", "ShahKelid/1"}} {
		if ctx.Err() != nil {
			break
		}
		a := h.fetch(ctx, r, p, try.suffix, try.agent)
		if a == nil {
			continue
		}
		switch a.response.StatusCode {
		case 200:
			if text, ok := configs.PlainLinks(string(a.body)); ok {
				if suffix == "/links_base64" {
					text = base64.StdEncoding.EncodeToString([]byte(text))
				}
				a.body = []byte(text)
				a.response.Header.Set("content-type", "text/plain; charset=utf-8")
				return a
			}
		case 406, 404:
			last = a
		default:
			return a
		}
	}
	return last
}

func usageHeader(sub store.LinkSubscription) string {
	total, expire := int64(0), int64(0)
	if sub.DataLimitBytes != nil {
		total = *sub.DataLimitBytes
	}
	if sub.ExpiresAt != nil {
		expire = sub.ExpiresAt.Unix()
	}
	return fmt.Sprintf("upload=0; download=%d; total=%d; expire=%d", sub.UsedBytes, total, expire)
}

func (h *Handler) serveConfigs(ctx context.Context, w http.ResponseWriter, r *http.Request, sub store.LinkSubscription, token, part string) {
	suffix := ""
	if part != "" {
		suffix = "/" + part
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	answers := h.ask(fetchCtx, r, sub, token, suffix)

	var reached, good []answer
	for _, a := range answers {
		if a.response == nil {
			continue
		}
		reached = append(reached, a)
		if a.response.StatusCode == 200 {
			good = append(good, a)
		}
	}
	if len(reached) == 0 {
		http.Error(w, "The service is temporarily unavailable", http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodGet && shaped[part] {
		if part == "" {
			good = h.compatible(fetchCtx, r, good)
		} else if want, check := explicitFormats[part]; check {
			usable := good[:0]
			for _, a := range good {
				if configs.Detect(string(a.body)) == want {
					usable = append(usable, a)
				}
			}
			if len(good) > 0 && len(usable) == 0 {
				http.Error(w, "Invalid panel response", http.StatusBadGateway)
				return
			}
			good = usable
		}
	}
	upstream := reached[0]
	if len(good) > 0 {
		upstream = good[0]
	}
	if upstream.response.StatusCode == http.StatusNotFound {
		notFound(w)
		return
	}

	ours := h.ours(ctx, token, sub)
	header := w.Header()
	for name, values := range upstream.response.Header {
		if notPassed[strings.ToLower(name)] {
			continue
		}
		for _, value := range values {
			header.Add(name, string(swapLink(value, upstream.panel.URL, ours)))
		}
	}
	// One volume across the panels: the app is told the whole, not one panel's share.
	userinfo := ""
	if len(sub.Panels) > 1 {
		userinfo = usageHeader(sub)
		header.Set("subscription-userinfo", userinfo)
	}
	// The panel names its own address here; the customer's page is the shop's link.
	header.Set("profile-web-page-url", ours)
	header.Set("cache-control", "no-store")
	if len(good) > 1 && part != "wireguard" {
		header.Del("content-disposition")
	}
	if len(good) > 0 && shaped[part] {
		if header.Get("profile-update-interval") == "" && !strings.HasPrefix(header.Get("content-type"), "application/zip") {
			for key, value := range configs.HeaderLines(string(upstream.body)) {
				if header.Get(key) == "" {
					header.Set(key, string(swapLink(value, upstream.panel.URL, ours)))
				}
			}
			if header.Get("profile-update-interval") == "" {
				header.Set("profile-update-interval", "12")
			}
		}
		if header.Get("subscription-userinfo") == "" {
			header.Set("subscription-userinfo", usageHeader(sub))
		}
	}

	if r.Method == http.MethodHead {
		w.WriteHeader(upstream.response.StatusCode)
		return
	}
	if len(good) == 0 {
		header.Del("content-disposition")
		header.Del("content-type")
		http.Error(w, http.StatusText(upstream.response.StatusCode), upstream.response.StatusCode)
		return
	}

	// WireGuard is a ZIP archive, never run text substitution on its bytes.
	archive := part == "wireguard" || strings.HasPrefix(header.Get("Content-Type"), "application/zip")
	bodies := make([]string, len(good))
	panelIDs := make([]string, len(good))
	for i, a := range good {
		bodies[i] = string(a.body)
		if !archive {
			bodies[i] = string(swapLink(bodies[i], a.panel.URL, ours))
		}
		panelIDs[i] = a.panel.PanelID
	}

	var out string
	ok := true
	switch {
	case archive:
		out, ok = h.shape(ctx, sub, bodies, panelIDs)
	case part == "raw":
		out, ok = h.rawProfile(ctx, sub, bodies, panelIDs, ours, userinfo)
	case shaped[part]:
		out, ok = h.shape(ctx, sub, bodies, panelIDs)
		out = configs.SetHeaderLine(out, "profile-web-page-url", ours)
		if userinfo != "" {
			// Where the panel writes its headers into the body too ("header placement").
			out = configs.SetHeaderLine(out, "subscription-userinfo", userinfo)
		}
	case part == "usage":
		out = bodies[0]
		if len(bodies) > 1 {
			out = mergeUsage(bodies)
		}
	default:
		out = bodies[0]
	}
	if !ok {
		header.Del("content-disposition")
		header.Del("content-type")
		http.Error(w, "Subscription temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(upstream.response.StatusCode)
	_, _ = io.WriteString(w, out)
}

// Apply group rules before serving configs. A failed catalog read must
// never turn a restricted selection into all the panel's hosts.
func (h *Handler) shape(ctx context.Context, sub store.LinkSubscription, bodies, panelIDs []string) (string, bool) {
	plans, usernames, err := h.plans(ctx, sub.ID, panelIDs)
	if err != nil {
		h.Log.Warn("subscription groups unavailable", "err", err)
		return "", false
	}
	if plans == nil {
		return configs.Merge(bodies), true
	}
	totals := configs.Totals{Username: sub.Username, Status: sub.Status, UsedBytes: sub.UsedBytes,
		DataLimitBytes: sub.DataLimitBytes, ExpiresAt: sub.ExpiresAt, OnHoldDurationSeconds: sub.OnHoldDurationSeconds}
	names := append([]string{sub.Username}, usernames...)
	result, _, ok := configs.Shape(bodies, plans, totals, h.Now(), names)
	if !ok {
		h.Log.Warn("subscription format or host selection unavailable", "subscription", sub.ID)
		return "", false
	}
	return result, true
}

// swapLink puts the shop's link in place of the panel's, plain and
// URL-encoded, with or without a trailing slash; in a base64 list of
// links too, where the panel may write its headers.
func swapLink(body, panelURL, ours string) []byte {
	bare, _, _ := strings.Cut(panelURL, "?")
	bare = strings.TrimRight(bare, "/")
	replacer := strings.NewReplacer(
		panelURL, ours,
		url.QueryEscape(panelURL), url.QueryEscape(ours),
		bare+"/", ours+"/",
		bare, ours,
		url.QueryEscape(bare+"/"), url.QueryEscape(ours+"/"),
		url.QueryEscape(bare), url.QueryEscape(ours),
	)
	return []byte(configs.Rewrite(body, replacer.Replace))
}

// mergeUsage gives several panels' usage history as one list of points;
// the page adds up those of the same time.
func mergeUsage(bodies []string) string {
	var points []any
	for _, body := range bodies {
		var value any
		if json.Unmarshal([]byte(body), &value) != nil {
			continue
		}
		var stats any = value
		if object, ok := value.(map[string]any); ok {
			for _, key := range []string{"stats", "data", "usage"} {
				if inner, ok := object[key]; ok {
					stats = inner
					break
				}
			}
		}
		switch list := stats.(type) {
		case []any:
			points = append(points, list...)
		case map[string]any:
			for _, inner := range list {
				if more, ok := inner.([]any); ok {
					points = append(points, more...)
				}
			}
		}
	}
	if points == nil {
		points = []any{}
	}
	out, _ := json.Marshal(map[string]any{"stats": points})
	return string(out)
}

// clientAddress is the visitor's address: the one Caddy, the only proxy in
// front, puts in X-Forwarded-For, else the connection's.
func clientAddress(r *http.Request) string {
	if forwardedFor := r.Header.Get("x-forwarded-for"); forwardedFor != "" {
		first, _, _ := strings.Cut(forwardedFor, ",")
		return strings.TrimSpace(first)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
