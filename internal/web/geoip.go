package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// GeoInfo describes the geographic country and ISP/network label for a client IP.
type GeoInfo struct {
	CountryCode string `json:"country_code,omitempty"`
	Country     string `json:"country,omitempty"`
	ISP         string `json:"isp,omitempty"`
}

type geoCacheEntry struct {
	info      GeoInfo
	expiresAt time.Time
}

// GeoIPLookup provides non-blocking, cached, rate-limited Country + ISP labeling for IPs.
// Local/private/Tailscale/AMPRNet ranges are classified instantaneously with zero network I/O.
type GeoIPLookup struct {
	mu           sync.RWMutex
	cache        map[string]geoCacheEntry
	inflight     map[string]bool
	sem          chan struct{}
	client       *http.Client
	primaryBase  string // e.g. "https://ipwho.is/"
	fallbackBase string // e.g. "http://ip-api.com/json/"
	disabled     bool
}

const (
	geoPositiveTTL = 24 * time.Hour
	geoNegativeTTL = 10 * time.Minute
	geoMaxCache    = 4096
)

var (
	cidrCGNAT = mustParseCIDR("100.64.0.0/10")
	cidrAMPR  = mustParseCIDR("44.0.0.0/8")
)

func mustParseCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

func NewGeoIPLookup() *GeoIPLookup {
	return &GeoIPLookup{
		cache:        make(map[string]geoCacheEntry),
		inflight:     make(map[string]bool),
		sem:          make(chan struct{}, 4),
		client:       &http.Client{Timeout: 3 * time.Second},
		primaryBase:  "https://ipwho.is/",
		fallbackBase: "http://ip-api.com/json/",
	}
}

// classifySpecialIP labels loopback, RFC1918 LAN, Tailscale/CGNAT, and AMPRNet IPs locally.
func classifySpecialIP(ipStr string) (GeoInfo, bool) {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return GeoInfo{}, false
	}
	if ip.IsLoopback() {
		return GeoInfo{CountryCode: "LOCAL", Country: "Local", ISP: "Loopback"}, true
	}
	if cidrCGNAT.Contains(ip) {
		return GeoInfo{CountryCode: "VPN", Country: "VPN", ISP: "Tailscale / CGNAT"}, true
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return GeoInfo{CountryCode: "LAN", Country: "Private", ISP: "Private LAN"}, true
	}
	if cidrAMPR.Contains(ip) {
		return GeoInfo{CountryCode: "AMPR", Country: "AMPRNet", ISP: "AMPRNet (44/8 Amateur Radio)"}, true
	}
	return GeoInfo{}, false
}

// LookupImmediate returns any local classification or cached GeoInfo immediately (never blocks on I/O).
func (g *GeoIPLookup) LookupImmediate(ipStr, cfCountryHint string) (GeoInfo, bool) {
	ipStr = strings.TrimSpace(ipStr)
	if ipStr == "" {
		return GeoInfo{}, false
	}
	if info, ok := classifySpecialIP(ipStr); ok {
		return info, true
	}
	now := time.Now()
	g.mu.RLock()
	ent, ok := g.cache[ipStr]
	g.mu.RUnlock()
	if ok && now.Before(ent.expiresAt) {
		return ent.info, true
	}
	if cc := normalizeCountryCode(cfCountryHint); cc != "" {
		return GeoInfo{CountryCode: cc}, false
	}
	return GeoInfo{}, false
}

// ResolveAsync ensures a public IP has its Country + ISP resolved in the background.
// Returns immediately with whatever info is already available locally/cached.
func (g *GeoIPLookup) ResolveAsync(ipStr, cfCountryHint string, onResolved func(ip string, info GeoInfo)) GeoInfo {
	info, complete := g.LookupImmediate(ipStr, cfCountryHint)
	if complete || g == nil {
		return info
	}
	ipStr = strings.TrimSpace(ipStr)
	if net.ParseIP(ipStr) == nil {
		return info
	}

	g.mu.Lock()
	if g.disabled || g.inflight[ipStr] {
		g.mu.Unlock()
		return info
	}
	if ent, ok := g.cache[ipStr]; ok && time.Now().Before(ent.expiresAt) {
		g.mu.Unlock()
		return ent.info
	}
	g.inflight[ipStr] = true
	g.mu.Unlock()

	go func(targetIP, ccHint string) {
		defer func() {
			g.mu.Lock()
			delete(g.inflight, targetIP)
			g.mu.Unlock()
		}()

		select {
		case g.sem <- struct{}{}:
			defer func() { <-g.sem }()
		default:
			// All lookup slots busy; skip quietly so request bursts never pile up goroutines.
			return
		}

		resolved, ok := g.fetchRemote(targetIP)
		if !ok && ccHint != "" {
			resolved = GeoInfo{CountryCode: normalizeCountryCode(ccHint)}
		}

		ttl := geoNegativeTTL
		if ok {
			ttl = geoPositiveTTL
		}
		g.putCache(targetIP, resolved, ttl)

		if (resolved.CountryCode != "" || resolved.ISP != "") && onResolved != nil {
			onResolved(targetIP, resolved)
		}
	}(ipStr, cfCountryHint)

	return info
}

func (g *GeoIPLookup) putCache(ipStr string, info GeoInfo, ttl time.Duration) {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.cache) >= geoMaxCache {
		for k, v := range g.cache {
			if now.After(v.expiresAt) {
				delete(g.cache, k)
			}
		}
		if len(g.cache) >= geoMaxCache {
			// Evict ~25% arbitrarily to bound memory.
			n := 0
			for k := range g.cache {
				delete(g.cache, k)
				n++
				if n >= geoMaxCache/4 {
					break
				}
			}
		}
	}
	g.cache[ipStr] = geoCacheEntry{info: info, expiresAt: now.Add(ttl)}
}

func (g *GeoIPLookup) fetchRemote(ipStr string) (GeoInfo, bool) {
	if g.primaryBase != "" {
		if info, ok := g.queryIPWhoIs(ipStr); ok {
			return info, true
		}
	}
	if g.fallbackBase != "" {
		if info, ok := g.queryIPAPI(ipStr); ok {
			return info, true
		}
	}
	return GeoInfo{}, false
}

func (g *GeoIPLookup) queryIPWhoIs(ipStr string) (GeoInfo, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	endpoint := strings.TrimRight(g.primaryBase, "/") + "/" + url.PathEscape(ipStr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return GeoInfo{}, false
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sdr-voter/geoip")
	resp, err := g.client.Do(req)
	if err != nil {
		return GeoInfo{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return GeoInfo{}, false
	}
	var payload struct {
		Success     bool   `json:"success"`
		Country     string `json:"country"`
		CountryCode string `json:"country_code"`
		Connection  struct {
			ISP string `json:"isp"`
			Org string `json:"org"`
		} `json:"connection"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil || !payload.Success {
		return GeoInfo{}, false
	}
	isp := strings.TrimSpace(payload.Connection.ISP)
	if isp == "" {
		isp = strings.TrimSpace(payload.Connection.Org)
	}
	return GeoInfo{
		CountryCode: normalizeCountryCode(payload.CountryCode),
		Country:     strings.TrimSpace(payload.Country),
		ISP:         truncateGeo(isp, 64),
	}, true
}

func (g *GeoIPLookup) queryIPAPI(ipStr string) (GeoInfo, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	endpoint := fmt.Sprintf("%s/%s?fields=status,country,countryCode,isp,org", strings.TrimRight(g.fallbackBase, "/"), url.PathEscape(ipStr))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return GeoInfo{}, false
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sdr-voter/geoip")
	resp, err := g.client.Do(req)
	if err != nil {
		return GeoInfo{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return GeoInfo{}, false
	}
	var payload struct {
		Status      string `json:"status"`
		Country     string `json:"country"`
		CountryCode string `json:"countryCode"`
		ISP         string `json:"isp"`
		Org         string `json:"org"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil || payload.Status != "success" {
		return GeoInfo{}, false
	}
	isp := strings.TrimSpace(payload.ISP)
	if isp == "" {
		isp = strings.TrimSpace(payload.Org)
	}
	return GeoInfo{
		CountryCode: normalizeCountryCode(payload.CountryCode),
		Country:     strings.TrimSpace(payload.Country),
		ISP:         truncateGeo(isp, 64),
	}, true
}

func normalizeCountryCode(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) != 2 || s == "XX" || s == "T1" {
		return ""
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return ""
		}
	}
	return s
}

func truncateGeo(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
