package link

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/danialrahimian/shahkelid/panel/internal/configs"
	"github.com/danialrahimian/shahkelid/panel/internal/store"
)

var explicitFormats = map[string]configs.Format{
	"xray": configs.XrayJSON, "clash": configs.Clash, "clash_meta": configs.Clash,
	"wireguard": configs.WireGuard, "sing_box": configs.SingBox, "outline": configs.Outline,
}

// PasarGuard rules are local to a panel. Keep the first usable panel's
// choice for the app and ask only incompatible panels for that format.
// No credentials are used and no refused request is retried here.
func (h *Handler) compatible(ctx context.Context, r *http.Request, good []answer) []answer {
	if len(good) < 2 {
		return good
	}
	formats := make([]configs.Format, len(good))
	first := -1
	for i, a := range good {
		formats[i] = configs.Detect(string(a.body))
		if first < 0 && formats[i] != configs.Unknown {
			first = i
		}
	}
	if first < 0 {
		return good[:1]
	}
	want := formats[first]
	suffix := map[configs.Format]string{
		configs.Links: "/links", configs.XrayJSON: "/xray", configs.SingBox: "/sing_box",
		configs.Clash: "/clash", configs.Outline: "/outline", configs.WireGuard: "/wireguard",
	}[want]
	if want == configs.Clash && metaClient.MatchString(r.UserAgent()) {
		suffix = "/clash_meta"
	}
	var wg sync.WaitGroup
	for i, a := range good {
		if formats[i] == want {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var retry *answer
			if want == configs.Links {
				retry = h.linksOf(ctx, r, a.panel, suffix)
			} else {
				retry = h.fetch(ctx, r, a.panel, suffix, "")
			}
			if retry != nil && retry.response.StatusCode == 200 && configs.Detect(string(retry.body)) == want {
				good[i], formats[i] = *retry, want
			}
		}()
	}
	wg.Wait()
	out := []answer{good[first]}
	for i, a := range good {
		if i != first && formats[i] == want {
			out = append(out, a)
		}
	}
	return out
}

// rawProfile keeps the public PasarGuard envelope. Only use links the
// panel explicitly allowed in /raw, including an intentionally empty list.
func (h *Handler) rawProfile(ctx context.Context, sub store.LinkSubscription, bodies, ids []string, ours, userinfo string) (string, bool) {
	var root, profile map[string]any
	var lists, sources []string
	for i, text := range bodies {
		var raw map[string]any
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if decoder.Decode(&raw) != nil {
			continue
		}
		body, ok := raw["body"].(map[string]any)
		if !ok {
			continue
		}
		links, ok := body["links"].([]any)
		if !ok {
			continue
		}
		if root == nil {
			root, profile = raw, body
		}
		var lines []string
		for _, link := range links {
			if line, ok := link.(string); ok {
				lines = append(lines, line)
			}
		}
		if text, ok := configs.PlainLinks(strings.Join(lines, "\n")); ok {
			lists, sources = append(lists, text), append(sources, ids[i])
		}
	}
	if root == nil {
		return "", false
	}
	links := []string{}
	if len(lists) > 0 {
		result, ok := h.shape(ctx, sub, lists, sources)
		if !ok {
			return "", false
		}
		for _, line := range strings.Split(result, "\n") {
			if line != "" && !strings.HasPrefix(line, "#") {
				links = append(links, line)
			}
		}
	}
	profile["links"] = links
	if user, ok := profile["user"].(map[string]any); ok && userinfo != "" {
		user["used_traffic"], user["data_limit"], user["expire"], user["status"] = sub.UsedBytes, sub.DataLimitBytes, sub.ExpiresAt, sub.Status
	}
	headers, _ := root["headers"].(map[string]any)
	if headers == nil {
		headers = map[string]any{}
		root["headers"] = headers
	}
	headers["profile-web-page-url"] = ours
	if userinfo != "" {
		headers["subscription-userinfo"] = userinfo
	}
	body, err := json.Marshal(root)
	return string(body), err == nil
}
