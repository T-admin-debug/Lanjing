package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// DNS IP 缓存：系统 DNS 失败时用缓存 IP 直连（SNI 仍用原域名）
const TARGET_HOST = "lanjing.venustech.com.cn"
const dnsCacheMaxAge = 7 * 24 * time.Hour // 缓存有效期 7 天

type DNSCache struct {
	IP   string    `json:"ip"`
	Time time.Time `json:"time"`
}

var dnsCacheMu sync.Mutex
var dnsCache DNSCache
var dnsLastSave time.Time // 上次写盘时间，避免每次请求都写

func dnsCachePath() string {
	return filepath.Join(filepath.Dir(configPath), "dnscache.json")
}

func loadDNSCache() {
	f, err := os.Open(dnsCachePath())
	if err != nil {
		return
	}
	defer f.Close()
	var c DNSCache
	if json.NewDecoder(f).Decode(&c) == nil {
		dnsCacheMu.Lock()
		dnsCache = c
		dnsCacheMu.Unlock()
	}
}

func saveDNSCache() {
	dnsCacheMu.Lock()
	c := dnsCache
	dnsCacheMu.Unlock()
	data, err := json.Marshal(c)
	if err != nil {
		return
	}
	atomicWriteFile(dnsCachePath(), data)
}

// 记录成功解析到的 IP（只要 host 是目标域名）
func rememberIP(host string, conn net.Conn) {
	if host != TARGET_HOST {
		return
	}
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok && tcp.IP != nil {
		ip := tcp.IP.String()
		dnsCacheMu.Lock()
		changed := dnsCache.IP != ip
		if changed {
			dnsCache = DNSCache{IP: ip, Time: time.Now()}
		} else {
			dnsCache.Time = time.Now() // IP 没变也刷新时间，保持缓存新鲜
		}
		needSave := changed || time.Since(dnsLastSave) > time.Hour
		if needSave {
			dnsLastSave = time.Now()
		}
		dnsCacheMu.Unlock()
		if needSave {
			saveDNSCache()
		}
	}
}

// 取有效缓存 IP（过期返回空）
func cachedIP() string {
	dnsCacheMu.Lock()
	defer dnsCacheMu.Unlock()
	if dnsCache.IP == "" || time.Since(dnsCache.Time) > dnsCacheMaxAge {
		return ""
	}
	return dnsCache.IP
}

// 自定义 DialContext：正常解析失败时用缓存 IP 直连
func dialWithDNSFallback(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	d := &net.Dialer{Timeout: 10 * time.Second}

	// 先正常连接（系统 DNS）
	conn, err := d.DialContext(ctx, network, addr)
	if err == nil {
		rememberIP(host, conn) // 成功：缓存实际 IP
		return conn, nil
	}

	// DNS 失败：仅对目标域名用缓存 IP 兜底
	if host == TARGET_HOST {
		if ip := cachedIP(); ip != "" {
			fallback := net.JoinHostPort(ip, port)
			if c2, e2 := d.DialContext(ctx, network, fallback); e2 == nil {
				return c2, nil // 成功！SNI 由 Transport 用 URL host（域名）自动设置
			}
		}
	}
	return nil, err
}
