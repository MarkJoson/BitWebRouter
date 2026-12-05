package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// Fetch through this WAN's source address, routing mark and DNS. Check the
// resolved address at dial time, including every redirect.
func fetchRemoteProfile(ctx context.Context, c config, w *wan, raw string) (string, error) {
	if !subscriptionURL(raw) || len(w.Lease.DNS) == 0 {
		return "", errors.New("请输入 HTTPS 配置地址，并检查出口 DNS")
	}
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		d := wanDialer(w, network == "udp")
		return d.DialContext(ctx, network, net.JoinHostPort(w.Lease.DNS[0].String(), "53"))
	}}
	dial := wanDialer(w, false)
	tr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := resolver.LookupNetIP(ctx, "ip4", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			ip = ip.Unmap()
			if c.protected(ip) || ip.IsPrivate() || w.Lease.Subnet.Contains(ip) || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
				continue
			}
			return dial.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
		}
		return nil, errors.New("配置地址必须是公网地址")
	}}
	client := http.Client{Transport: tr, Timeout: 9 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 || !subscriptionURL(req.URL.String()) {
			return errors.New("无效的配置重定向")
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return "", errors.New("无效的配置地址")
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("本组出口无法下载远程配置")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", errors.New("配置服务器未返回成功响应")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProfile+1))
	if err != nil || len(body) > maxProfile {
		return "", errors.New("配置下载失败或超过 1 MiB")
	}
	return string(body), nil
}
