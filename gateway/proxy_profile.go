package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const maxProfile = 1 << 20
const proxyBinary = "/usr/libexec/campus-gateway/mihomo"
const panelAssets = "/usr/share/campus-gateway/metacubexd"

type proxyProfile struct {
	Enabled    bool
	Selections string // JSON object keyed by selector name.
	Config     string // Sanitized JSON, including any provider credentials. Never returned to a client.
}

func (p proxyProfile) selectedNodes() (map[string]string, error) {
	choices := map[string]string{}
	if p.Selections != "" {
		if err := json.Unmarshal([]byte(p.Selections), &choices); err != nil || choices == nil {
			return nil, errors.New("invalid stored proxy selections")
		}
	}
	return choices, nil
}

var safeField = regexp.MustCompile("^[a-z][a-z0-9-]{0,40}$")

func subscriptionURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && len(s) <= 4096
}

func checkProfileNode(n *yaml.Node, depth int) error {
	if depth > 40 || n.Kind == yaml.AliasNode || n.Anchor != "" || strings.HasPrefix(n.Tag, "!") && !strings.HasPrefix(n.Tag, "!!") {
		return errors.New("不支持 YAML 引用、自定义类型或过深的嵌套")
	}
	for _, child := range n.Content {
		if err := checkProfileNode(child, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func importProfile(value string) (string, error) {
	return parseProfile(value, "")
}

func parseProfile(value, sourceURL string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > maxProfile {
		return "", errors.New("请输入订阅地址或 1 MiB 以内的配置")
	}
	var doc map[string]any
	if subscriptionURL(value) {
		doc = map[string]any{
			"proxy-providers": map[string]any{"subscription": map[string]any{"type": "http", "url": value, "interval": 3600}},
			"proxy-groups":    []any{map[string]any{"name": "订阅节点", "type": "select", "use": []string{"subscription"}}},
			"rules":           []string{"MATCH,订阅节点"},
		}
	} else {
		var n yaml.Node
		dec := yaml.NewDecoder(strings.NewReader(value))
		if dec.Decode(&n) != nil || dec.Decode(new(yaml.Node)) != io.EOF {
			return "", errors.New("请输入 HTTPS 订阅或单个 YAML 配置")
		}
		if err := checkProfileNode(&n, 0); err != nil {
			return "", err
		}
		if n.Decode(&doc) != nil || doc == nil {
			return "", errors.New("无效的 Clash 配置")
		}
	}
	for k := range doc {
		if !slices.Contains([]string{"proxies", "proxy-providers", "rules", "rule-providers", "proxy-groups"}, k) {
			if !safeField.MatchString(k) {
				k = "未知字段"
			}
			return "", fmt.Errorf("不支持顶层字段 %s。请仅导入节点、策略组、规则及 HTTP provider", k)
		}
	}
	if len(doc) == 0 {
		return "", errors.New("空配置")
	}
	for _, key := range []string{"proxy-providers", "rule-providers"} {
		if doc[key] == nil {
			continue
		}
		providers, ok := doc[key].(map[string]any)
		if !ok || len(providers) > 32 {
			return "", errors.New("provider 必须为对象且最多 32 个")
		}
		for _, entry := range providers {
			p, ok := entry.(map[string]any)
			addr, _ := p["url"].(string)
			if !ok || p["type"] != "http" || !subscriptionURL(addr) {
				return "", errors.New("仅支持使用 HTTPS 地址的 HTTP provider")
			}
			for k := range p {
				if !slices.Contains([]string{"type", "url", "interval", "path", "behavior", "format", "health-check", "header", "filter", "exclude-filter"}, k) {
					return "", errors.New("provider 含有不支持的参数")
				}
			}
			delete(p, "path") // Mihomo derives a private cache filename from the URL.
			p["size-limit"] = maxProfile * 8
		}
	}
	// A remote node-only subscription should retain its refresh URL and
	// expose its nodes in a selector. A full profile keeps its own rules.
	if sourceURL != "" && len(doc) == 1 && doc["proxies"] != nil {
		return importProfile(sourceURL)
	}
	if doc["rules"] == nil {
		doc["rules"] = []string{"MATCH,DIRECT"}
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return "", errors.New("配置中包含不支持的值")
	}
	return string(b), nil
}

func runtimeProfile(profile string, w *wan) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(profile), &doc); err != nil {
		return nil, err
	}
	var servers []string
	for _, ip := range w.Lease.DNS {
		servers = append(servers, ip.String())
	}
	if len(servers) == 0 {
		return nil, errors.New("WAN 未提供 DNS")
	}
	doc["mode"] = "rule"
	doc["ipv6"] = false
	doc["log-level"] = "silent"
	doc["external-controller-unix"] = "/data/api.sock"
	doc["dns"] = map[string]any{"enable": true, "listen": w.proxyPeer() + ":1053", "ipv6": false, "enhanced-mode": "redir-host", "default-nameserver": servers, "nameserver": servers, "proxy-server-nameserver": servers}
	doc["tun"] = map[string]any{"enable": true, "stack": "gvisor", "device": w.tunName(), "file-descriptor": 3, "mtu": 1500, "auto-route": false, "auto-detect-interface": false, "dns-hijack": []string{"any:53", "tcp://any:53"}}
	return json.Marshal(doc)
}
