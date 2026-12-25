package configs

import (
	"archive/zip"
	"bytes"
	"fmt"
	"regexp"
	"strings"
)

// PasarGuard names each .conf after its host. Match and copy compressed
// entries without extracting files or modifying keys and tunnel settings.
func wireGuardAnswer(body string) parsed {
	z, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
	if err != nil {
		return parsed{}
	}
	p := parsed{format: WireGuard}
	protocol := "wireguard"
	for _, f := range z.File {
		if !f.Mode().IsRegular() || !strings.HasSuffix(f.Name, ".conf") || strings.ContainsAny(f.Name, `/\`) {
			return parsed{}
		}
		p.tunnels = append(p.tunnels, f)
		p.configs = append(p.configs, Fingerprint{Name: strings.TrimSuffix(f.Name, ".conf"), Protocol: &protocol})
	}
	return p
}

var unsafeName = regexp.MustCompile(`[\\/:*?"<>| \x00-\x1f\x7f]`)
var deviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[1-9]|lpt[1-9])(\.|$)`)

func shapeWireGuard(answers []parsed, list []kept) (string, error) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	used := map[string]bool{}
	for _, k := range list {
		file := *answers[k.index].tunnels[k.item]
		name := strings.Trim(unsafeName.ReplaceAllString(k.name, "_"), ".")
		if name == "" {
			name = "config"
		}
		if deviceName.MatchString(name) {
			name = "_" + name
		}
		base := []rune(name)
		limit := 64
		if len(base) <= 15 {
			limit = 15
		}
		name = string(base[:min(limit, len(base))])
		for i := 2; used[strings.ToLower(name)]; i++ {
			suffix := fmt.Sprintf("-%d", i)
			name = string(base[:min(limit-len(suffix), len(base))]) + suffix
		}
		used[strings.ToLower(name)] = true
		file.Name = name + ".conf"
		if err := z.Copy(&file); err != nil {
			return "", err
		}
	}
	if err := z.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}
