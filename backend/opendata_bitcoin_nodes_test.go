package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAggregateBitnodesNetworkMix(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "bitnodes_latest.json"))
	if err != nil {
		t.Fatalf("read bitnodes_latest.json: %v", err)
	}
	var snap btcBitnodesSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("unmarshal bitnodes_latest.json: %v", err)
	}

	agg := aggregateBitnodes(&snap)
	if agg.Reachable != 300 {
		t.Errorf("Reachable = %d, want 300", agg.Reachable)
	}
	if agg.Network.Tor != 140 {
		t.Errorf("Network.Tor = %d, want 140", agg.Network.Tor)
	}
	if agg.Network.I2P != 55 {
		t.Errorf("Network.I2P = %d, want 55", agg.Network.I2P)
	}
	if agg.Network.IPv4 != 88 {
		t.Errorf("Network.IPv4 = %d, want 88", agg.Network.IPv4)
	}
	if agg.Network.IPv6 != 15 {
		t.Errorf("Network.IPv6 = %d, want 15", agg.Network.IPv6)
	}
	if agg.Network.CJDNS != 2 {
		t.Errorf("Network.CJDNS = %d, want 2", agg.Network.CJDNS)
	}
	if agg.Clearnet != 103 {
		t.Errorf("Clearnet = %d, want 103 (88 IPv4 + 15 IPv6)", agg.Clearnet)
	}
	if agg.ClientCounts["Bitcoin Core"] != 250 {
		t.Errorf("Bitcoin Core count = %d, want 250", agg.ClientCounts["Bitcoin Core"])
	}
	if agg.ClientCounts["Bitcoin Knots"] != 48 {
		t.Errorf("Bitcoin Knots count = %d, want 48", agg.ClientCounts["Bitcoin Knots"])
	}
	if agg.ClientCounts["btcd"] != 2 {
		t.Errorf("btcd count = %d, want 2", agg.ClientCounts["btcd"])
	}
	if agg.CoreVersionCount["28.x"] != 140 || agg.CoreVersionCount["27.x"] != 80 || agg.CoreVersionCount["26.x"] != 30 {
		t.Errorf("CoreVersionCount = %+v, want 28.x:140 27.x:80 26.x:30", agg.CoreVersionCount)
	}
}

type hostRewriteRoundTripper struct {
	handler http.Handler
}

func (rt hostRewriteRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func TestBitnodesRedirect(t *testing.T) {
	fixtureRaw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "bitnodes_latest.json"))
	if err != nil {
		t.Fatalf("read bitnodes_latest.json: %v", err)
	}

	origTransport := btcHTTPClient.Transport
	origURL := btcBitnodesLatestURL
	defer func() {
		btcHTTPClient.Transport = origTransport
		btcBitnodesLatestURL = origURL
	}()

	// Case 1: 302 from bitnodes.io to btcnodes.io is followed once and succeeds.
	var sawCompatHeader atomic.Bool
	btcHTTPClient.Transport = hostRewriteRoundTripper{
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Host {
			case "bitnodes.io":
				w.Header().Set("Location", "https://btcnodes.io/api/v1/snapshots/latest/")
				w.Header().Set("x-bitnodes-route", "compatibility-backend")
				w.WriteHeader(http.StatusFound)
			case "btcnodes.io":
				sawCompatHeader.Store(true)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(fixtureRaw)
			default:
				http.NotFound(w, r)
			}
		}),
	}
	btcBitnodesLatestURL = "https://bitnodes.io/api/v1/snapshots/latest/"
	snap, code := fetchBitnodesSnapshot(context.Background())
	if code != "" || snap == nil || len(snap.Nodes) != 300 || !sawCompatHeader.Load() {
		t.Fatalf("expected 302 to btcnodes.io to succeed; got code=%q snap=%v", code, snap != nil)
	}

	// Case 2: 302 to an unallowlisted host -> bad_response.
	btcHTTPClient.Transport = hostRewriteRoundTripper{
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://evil.example.com/api/v1/snapshots/latest/")
			w.WriteHeader(http.StatusFound)
		}),
	}
	if _, code := fetchBitnodesSnapshot(context.Background()); code != "bad_response" {
		t.Errorf("redirect to non-allowlisted host: code = %q, want bad_response", code)
	}

	// Case 3: Second redirect (even between allowlisted hosts) -> bad_response.
	btcHTTPClient.Transport = hostRewriteRoundTripper{
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/step2") {
				w.Header().Set("Location", "https://bitnodes.io/step3")
				w.WriteHeader(http.StatusFound)
				return
			}
			w.Header().Set("Location", "https://btcnodes.io/step2")
			w.WriteHeader(http.StatusFound)
		}),
	}
	if _, code := fetchBitnodesSnapshot(context.Background()); code != "bad_response" {
		t.Errorf("second redirect: code = %q, want bad_response", code)
	}
}

func TestMergeJoinIPs(t *testing.T) {
	ranges := []dbipRangeRow{
		{
			Start:   netip.MustParseAddr("10.0.0.10"),
			End:     netip.MustParseAddr("10.0.0.20"),
			Country: "US",
			ASN:     15169,
			Org:     "Google LLC",
		},
		{
			Start:   netip.MustParseAddr("88.198.0.0"),
			End:     netip.MustParseAddr("88.198.0.255"),
			Country: "DE",
			ASN:     24940,
			Org:     "Hetzner Online GmbH",
		},
		{
			Start:   netip.MustParseAddr("2a01:4f8::"),
			End:     netip.MustParseAddr("2a01:4f8:ffff:ffff:ffff:ffff:ffff:ffff"),
			Country: "DE",
			ASN:     24940,
			Org:     "Hetzner Online GmbH",
		},
	}

	ips := []netip.Addr{
		netip.MustParseAddr("10.0.0.9"),    // below first range (unresolved)
		netip.MustParseAddr("10.0.0.10"),   // lower boundary of range 1
		netip.MustParseAddr("10.0.0.20"),   // upper boundary of range 1
		netip.MustParseAddr("10.0.0.21"),   // gap between range 1 and range 2 (unresolved)
		netip.MustParseAddr("88.198.0.42"), // inside range 2
		netip.MustParseAddr("2001:db8::1"), // IPv6 before range 3 (unresolved)
		netip.MustParseAddr("2a01:4f8::1"), // IPv6 lower boundary
		netip.MustParseAddr("2c00::1"),     // IPv6 after last range (unresolved)
	}
	slices.SortFunc(ips, func(a, b netip.Addr) int { return a.Compare(b) })

	hits := mergeJoinIPs(ips, slices.Values(ranges))
	if len(hits) != 4 {
		t.Fatalf("len(hits) = %d, want 4; hits=%+v", len(hits), hits)
	}
	if h := hits[netip.MustParseAddr("10.0.0.10")]; h.Country != "US" || h.ASN != 15169 {
		t.Errorf("10.0.0.10 hit = %+v, want US / 15169", h)
	}
	if h := hits[netip.MustParseAddr("10.0.0.20")]; h.Country != "US" || h.ASN != 15169 {
		t.Errorf("10.0.0.20 hit = %+v, want US / 15169", h)
	}
	if h := hits[netip.MustParseAddr("88.198.0.42")]; h.Country != "DE" || h.ASN != 24940 {
		t.Errorf("88.198.0.42 hit = %+v, want DE / 24940", h)
	}
	if h := hits[netip.MustParseAddr("2a01:4f8::1")]; h.Country != "DE" || h.ASN != 24940 {
		t.Errorf("2a01:4f8::1 hit = %+v, want DE / 24940", h)
	}
	if _, ok := hits[netip.MustParseAddr("10.0.0.9")]; ok {
		t.Errorf("10.0.0.9 should be unresolved")
	}
	if _, ok := hits[netip.MustParseAddr("10.0.0.21")]; ok {
		t.Errorf("10.0.0.21 should be unresolved")
	}
}

func TestNodeConcentration(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "bitnodes_latest.json"))
	if err != nil {
		t.Fatalf("read bitnodes_latest.json: %v", err)
	}
	var snap btcBitnodesSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	agg := aggregateBitnodes(&snap)

	cPath := filepath.Join("testdata", "bitcoin", "dbip_country_sample.csv.gz")
	aPath := filepath.Join("testdata", "bitcoin", "dbip_asn_sample.csv.gz")
	geoHits := make(map[netip.Addr]geoHit, len(agg.SortedIPs))
	mergeJoinIPsInto(geoHits, agg.SortedIPs, streamDBIPCountryGz(cPath))
	mergeJoinIPsInto(geoHits, agg.SortedIPs, streamDBIPASNGz(aPath))

	dist := computeNodeDistribution(agg, geoHits)
	// Clearnet = 103 (88 IPv4 + 15 IPv6). 2 IPs in 198.51.100.x are unresolved.
	// Resolved = 101:
	//   AS24940 Hetzner (DE, cloud): 30 IPv4 + 8 IPv6 = 38
	//   AS63949 Akamai/Linode (US, cloud): 25 IPv4 + 7 IPv6 = 32
	//   AS16276 OVH (FR, cloud): 15 IPv4 = 15
	//   AS15169 Google Cloud (US, cloud): 10 IPv4 = 10
	//   AS7922 Comcast (US, ISP): 6 IPv4 = 6
	// Countries: US = 32 + 10 + 6 = 48, DE = 38, FR = 15 (Unknown = 2).
	//   48/101 <= 50%, 48+38 = 86 > 50% -> Country Nakamoto = 2.
	// ASNs: 38 + 32 = 70 > 50% of 101 -> ASN Nakamoto = 2.
	// Cloud nodes: 38 + 32 + 15 + 10 = 95 / 103 = 92.233%.
	if dist.Unresolved != 2 {
		t.Errorf("Unresolved = %d, want 2", dist.Unresolved)
	}
	if dist.CountryNakamoto.Value != 2 {
		t.Errorf("CountryNakamoto.Value = %v, want 2", dist.CountryNakamoto.Value)
	}
	if dist.ASNNakamoto.Value != 2 {
		t.Errorf("ASNNakamoto.Value = %v, want 2", dist.ASNNakamoto.Value)
	}
	wantCloud := 95.0 / 103.0 * 100.0
	if math.Abs(dist.CloudShare.Value-wantCloud) > 0.05 {
		t.Errorf("CloudShare.Value = %.2f, want %.2f", dist.CloudShare.Value, wantCloud)
	}
	if dist.ASNHHI.Value <= 2000 {
		t.Errorf("ASNHHI.Value = %.2f, want > 2000", dist.ASNHHI.Value)
	}

	// Principle 10: every concentration metric carries denominator, unit, coverage_pct, and method.
	// CloudShare & ASNHHI cover all 103 clearnet nodes; ASNNakamoto & CountryNakamoto exclude Unknown (n=101).
	for name, tc := range map[string]struct {
		m     BtcConcentrationMetric
		denom int64
	}{
		"CloudShare":      {dist.CloudShare, 103},
		"ASNHHI":          {dist.ASNHHI, 103},
		"ASNNakamoto":     {dist.ASNNakamoto, 101},
		"CountryNakamoto": {dist.CountryNakamoto, 101},
	} {
		if tc.m.Denominator != tc.denom {
			t.Errorf("%s.Denominator = %d, want %d", name, tc.m.Denominator, tc.denom)
		}
		if tc.m.Unit != "clearnet nodes" {
			t.Errorf("%s.Unit = %q, want 'clearnet nodes'", name, tc.m.Unit)
		}
		wantCov := float64(tc.denom) / 300.0 * 100.0
		if math.Abs(tc.m.CoveragePct-wantCov) > 0.05 {
			t.Errorf("%s.CoveragePct = %.2f, want %.2f", name, tc.m.CoveragePct, wantCov)
		}
		if tc.m.Method == "" {
			t.Errorf("%s.Method is empty", name)
		}
	}
}

func TestDBIPMonthlyRefresh(t *testing.T) {
	countryRaw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "dbip_country_sample.csv.gz"))
	if err != nil {
		t.Fatalf("read dbip_country_sample.csv.gz: %v", err)
	}
	asnRaw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "dbip_asn_sample.csv.gz"))
	if err != nil {
		t.Fatalf("read dbip_asn_sample.csv.gz: %v", err)
	}

	var countryHits, asnHits atomic.Int32
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "dbip-country-lite-"):
			countryHits.Add(1)
			_, _ = w.Write(countryRaw)
		case strings.Contains(r.URL.Path, "dbip-asn-lite-"):
			asnHits.Add(1)
			_, _ = w.Write(asnRaw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := btcDBIPBaseURL
	btcDBIPBaseURL = srv.URL
	defer func() { btcDBIPBaseURL = origURL }()

	geoDir := t.TempDir()
	c1, a1, err := dbipFiles(context.Background(), geoDir, "2026-10")
	if err != nil {
		t.Fatalf("first dbipFiles(2026-10): %v", err)
	}
	if countryHits.Load() != 1 || asnHits.Load() != 1 {
		t.Fatalf("downloads = %d/%d, want 1/1", countryHits.Load(), asnHits.Load())
	}

	// Second call within the same month must not re-download.
	c2, a2, err := dbipFiles(context.Background(), geoDir, "2026-10")
	if err != nil {
		t.Fatalf("second dbipFiles(2026-10): %v", err)
	}
	if c1 != c2 || a1 != a2 {
		t.Errorf("paths changed within same month: %s/%s vs %s/%s", c1, a1, c2, a2)
	}
	if countryHits.Load() != 1 || asnHits.Load() != 1 {
		t.Errorf("re-downloaded within same month: %d/%d, want 1/1", countryHits.Load(), asnHits.Load())
	}

	// Next month download fails -> falls back to the previous month's files.
	failNext.Store(true)
	c3, a3, err := dbipFiles(context.Background(), geoDir, "2026-11")
	if err != nil {
		t.Fatalf("dbipFiles(2026-11) with upstream failure should keep previous files, got err: %v", err)
	}
	if c3 != c1 || a3 != a1 {
		t.Errorf("fallback paths = %s / %s, want %s / %s", c3, a3, c1, a1)
	}
}

func TestBitnodesPersisted(t *testing.T) {
	bitRaw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "bitnodes_latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	countryRaw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "dbip_country_sample.csv.gz"))
	if err != nil {
		t.Fatal(err)
	}
	asnRaw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "dbip_asn_sample.csv.gz"))
	if err != nil {
		t.Fatal(err)
	}

	var bitDown atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/bitnodes":
			if bitDown.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write(bitRaw)
		case strings.Contains(r.URL.Path, "dbip-country-lite-"):
			_, _ = w.Write(countryRaw)
		case strings.Contains(r.URL.Path, "dbip-asn-lite-"):
			_, _ = w.Write(asnRaw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origBit := btcBitnodesLatestURL
	origDBIP := btcDBIPBaseURL
	btcBitnodesLatestURL = srv.URL + "/bitnodes"
	btcDBIPBaseURL = srv.URL
	defer func() {
		btcBitnodesLatestURL = origBit
		btcDBIPBaseURL = origDBIP
	}()

	store := openTestRiskStore(t)
	geoDir := t.TempDir()
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	settings := (BitcoinConfig{}).settings()

	ns1 := newBtcNodesSyncer(store, settings, geoDir, func() time.Time { return now })
	nodes1, bitErr, geoErr := ns1.syncOnce(context.Background())
	if bitErr != "" || geoErr != "" || nodes1 == nil {
		t.Fatalf("ns1.syncOnce: bitErr=%q geoErr=%q nodes=%v", bitErr, geoErr, nodes1)
	}
	if nodes1.Reachable != 300 || nodes1.Clearnet != 103 {
		t.Fatalf("nodes1 = %+v", nodes1)
	}

	// Simulate server restart while Bitnodes is down: new syncer loads persisted snapshot from SQLite.
	bitDown.Store(true)
	svc := &bitcoinService{
		settings: settings,
		store:    store,
		now:      func() time.Time { return now.Add(1 * time.Hour) },
	}
	ns2 := newBtcNodesSyncer(store, settings, geoDir, svc.now)
	svc.nodes = ns2

	got, bitSt, dbipSt := ns2.get(context.Background(), svc)
	if got == nil || got.Reachable != 300 || got.Clearnet != 103 {
		t.Fatalf("expected persisted snapshot from btc_nodes_snapshot, got %+v", got)
	}
	if bitSt.Status != "ok" || dbipSt.Status != "ok" {
		t.Errorf("statuses = %+v / %+v, want ok / ok", bitSt, dbipSt)
	}
}

func TestClassifyBitnodesClientUnicodeNoPanic(t *testing.T) {
	// 'Ⱥ' (U+023A, 2 bytes in UTF-8) expands to 'ⱥ' (U+2C65, 3 bytes) under strings.ToLower.
	cases := []struct {
		ua        string
		wantCli   string
		wantMajor string
	}{
		{
			ua:        strings.Repeat("Ⱥ", 12) + "/Satoshi:28.1.0/",
			wantCli:   "Bitcoin Core",
			wantMajor: "28.x",
		},
		{
			ua:        strings.Repeat("Ⱥ", 20) + "satoshi:",
			wantCli:   "Bitcoin Core",
			wantMajor: "Other",
		},
		{
			ua:        "/İİİ/Satoshi:0.21.1(custom)/",
			wantCli:   "Bitcoin Core",
			wantMajor: "0.21.x",
		},
	}
	for _, tc := range cases {
		cli, major := classifyBitnodesClient(tc.ua)
		if cli != tc.wantCli || major != tc.wantMajor {
			t.Errorf("classifyBitnodesClient(%q) = (%q, %q), want (%q, %q)", tc.ua, cli, major, tc.wantCli, tc.wantMajor)
		}
	}
}

func TestBitnodesColdStartFailBackoff(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	origBit := btcBitnodesLatestURL
	btcBitnodesLatestURL = srv.URL + "/bitnodes"
	defer func() { btcBitnodesLatestURL = origBit }()

	store := openTestRiskStore(t)
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	settings := (BitcoinConfig{}).settings()
	svc := &bitcoinService{
		settings: settings,
		store:    store,
		now:      func() time.Time { return now },
	}
	ns := newBtcNodesSyncer(store, settings, t.TempDir(), svc.now)
	svc.nodes = ns

	// First cold-start call hits upstream and fails.
	got1, bitSt1, _ := ns.get(context.Background(), svc)
	if got1 != nil || bitSt1.Status != "error" {
		t.Fatalf("first call: got=%v status=%+v", got1, bitSt1)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after first call = %d, want 1", hits.Load())
	}

	// Second call 1 minute later must back off without hitting upstream again.
	now = now.Add(1 * time.Minute)
	got2, bitSt2, _ := ns.get(context.Background(), svc)
	if got2 != nil || bitSt2.Status != "error" {
		t.Fatalf("second call: got=%v status=%+v", got2, bitSt2)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits during backoff = %d, want 1", hits.Load())
	}
}

func TestBitnodesFailureBackoffSixHours(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	origBit := btcBitnodesLatestURL
	btcBitnodesLatestURL = srv.URL + "/bitnodes"
	defer func() { btcBitnodesLatestURL = origBit }()

	store := openTestRiskStore(t)
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	settings := (BitcoinConfig{}).settings()
	svc := &bitcoinService{
		settings: settings,
		store:    store,
		now:      func() time.Time { return now },
	}
	ns := newBtcNodesSyncer(store, settings, t.TempDir(), svc.now)
	svc.nodes = ns

	// Initial call gets 429.
	_, bitSt1, _ := ns.get(context.Background(), svc)
	if bitSt1.Status != "error" || bitSt1.Error != "rate_limited" {
		t.Fatalf("first call status = %+v, want error/rate_limited", bitSt1)
	}
	// Calls at +10m, +1h, +5h59m (via both get and hourlyTick) must not hit upstream again.
	for _, d := range []time.Duration{10 * time.Minute, 1 * time.Hour, 5*time.Hour + 59*time.Minute} {
		now = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC).Add(d)
		_, _, _ = ns.get(context.Background(), svc)
		ns.hourlyTick(context.Background())
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits within 6h after 429 = %d, want 1", hits.Load())
	}
}

func TestDBIPOversizedDownloadRejectedAndPreservesOldFile(t *testing.T) {
	countryRaw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "dbip_country_sample.csv.gz"))
	if err != nil {
		t.Fatalf("read sample: %v", err)
	}
	origCap := btcDBIPMaxBodyBytes
	btcDBIPMaxBodyBytes = int64(len(countryRaw) - 10)
	defer func() { btcDBIPMaxBodyBytes = origCap }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(countryRaw)
	}))
	defer srv.Close()

	origURL := btcDBIPBaseURL
	btcDBIPBaseURL = srv.URL
	defer func() { btcDBIPBaseURL = origURL }()

	geoDir := t.TempDir()
	oldFile := filepath.Join(geoDir, "dbip-country-lite-2026-09.csv.gz")
	if err := os.WriteFile(oldFile, countryRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	gotPath, err := ensureSingleDBIPFile(context.Background(), geoDir, "country", "2026-10", 3)
	if err == nil {
		t.Fatalf("ensureSingleDBIPFile with input exceeding cap (%d bytes) succeeded with path=%q, want error", btcDBIPMaxBodyBytes, gotPath)
	}
	if _, statErr := os.Stat(filepath.Join(geoDir, "dbip-country-lite-2026-10.csv.gz")); !os.IsNotExist(statErr) {
		t.Fatalf("expected truncated 2026-10 file not to exist, statErr=%v", statErr)
	}
	keptRaw, err := os.ReadFile(oldFile)
	if err != nil || len(keptRaw) != len(countryRaw) {
		t.Fatalf("old file was not preserved intact: len=%d err=%v", len(keptRaw), err)
	}
}

func TestDBIPPrevMonthFallbackAndDecompressionCap(t *testing.T) {
	countryRaw, err := os.ReadFile(filepath.Join("testdata", "bitcoin", "dbip_country_sample.csv.gz"))
	if err != nil {
		t.Fatalf("read sample: %v", err)
	}

	// 1. Cold-start on the 1st of the month: 2026-11 returns 404, 2026-10 succeeds.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "dbip-country-lite-2026-10.csv.gz") {
			_, _ = w.Write(countryRaw)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	origURL := btcDBIPBaseURL
	btcDBIPBaseURL = srv.URL
	defer func() { btcDBIPBaseURL = origURL }()

	gotPath, err := ensureSingleDBIPFile(context.Background(), t.TempDir(), "country", "2026-11", 3)
	if err != nil || !strings.HasSuffix(gotPath, "dbip-country-lite-2026-10.csv.gz") {
		t.Fatalf("prevMonth fallback got (%q, %v), want *-2026-10.csv.gz", gotPath, err)
	}

	// 2. Decompression bomb exceeding btcDBIPMaxDecompressedBytes is rejected.
	origDecomp := btcDBIPMaxDecompressedBytes
	btcDBIPMaxDecompressedBytes = 2048
	defer func() { btcDBIPMaxDecompressedBytes = origDecomp }()

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	for i := 0; i < 60; i++ {
		_, _ = gzw.Write([]byte("1.0.0.1,1.0.0.1,US\n"))
	}
	_, _ = gzw.Write([]byte(strings.Repeat("1.0.0.2,1.0.0.2,DE\n", 300)))
	_ = gzw.Close()

	bombSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(buf.Bytes())
	}))
	defer bombSrv.Close()
	btcDBIPBaseURL = bombSrv.URL

	if p, err := ensureSingleDBIPFile(context.Background(), t.TempDir(), "country", "2026-11", 3); err == nil {
		t.Fatalf("expected decompression bomb rejection, got path=%q", p)
	}
}

func TestBtcNodesEmptySlicesAndZeroGeoDenominator(t *testing.T) {
	snap := &btcBitnodesSnapshot{
		Timestamp:  1729000000,
		TotalNodes: 2,
		Nodes: map[string]json.RawMessage{
			"203.0.113.10:8333": json.RawMessage(`[70016, "/Knots:27.1.0/", 1728990000, 1033]`),
			"203.0.113.11:8333": json.RawMessage(`[70016, "/btcd:0.24.2/", 1728990000, 1033]`),
		},
	}
	agg := aggregateBitnodes(snap)
	nodes := computeNodeDistribution(agg, nil)
	if nodes.CoreVersions == nil || nodes.Clients == nil || nodes.Countries == nil || nodes.ASNs == nil {
		t.Fatalf("expected non-nil slices on BtcNodes, got CoreVersions=%v Countries=%v ASNs=%v", nodes.CoreVersions, nodes.Countries, nodes.ASNs)
	}
	if nodes.CountryNakamoto.Denominator != 0 || nodes.CountryNakamoto.CoveragePct != 0 || nodes.ASNNakamoto.Denominator != 0 || nodes.CloudShare.Denominator != 0 {
		t.Fatalf("expected zero denominator/coverage when geoByIP is empty, got country=%+v asn=%+v", nodes.CountryNakamoto, nodes.ASNNakamoto)
	}
	rawJSON, err := json.Marshal(nodes)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), `"core_versions":null`) || strings.Contains(string(rawJSON), `"countries":null`) || strings.Contains(string(rawJSON), `"asns":null`) {
		t.Fatalf("serialized BtcNodes contains null array: %s", string(rawJSON))
	}
}

func TestBtcCountryNamesMatchWorldGeoJSON(t *testing.T) {
	checks := map[string]string{
		"CN": "China",
		"TH": "Thailand",
		"HU": "Hungary",
		"AE": "United Arab Emirates",
		"RS": "Republic of Serbia",
		"CZ": "Czech Republic",
		"SI": "Slovenia",
		"SK": "Slovakia",
		"BS": "The Bahamas",
		"SZ": "Swaziland",
		"TL": "East Timor",
		"GW": "Guinea Bissau",
		"PS": "West Bank",
		"XK": "Kosovo",
		"MT": "Malta",
	}
	for cc, want := range checks {
		if got := btcCountryName(cc); got != want {
			t.Errorf("btcCountryName(%q) = %q, want %q", cc, got, want)
		}
	}
}

func TestComputeNodeDistributionTracksASNUnresolvedAndHonestNakamotoDenom(t *testing.T) {
	ip1 := netip.MustParseAddr("1.1.1.1")
	ip2 := netip.MustParseAddr("2.2.2.2")
	ip3 := netip.MustParseAddr("2001:db8::1")
	agg := btcNodeAgg{
		AsOf:             "2026-11-24T00:00:00Z",
		Reachable:        10,
		Clearnet:         3,
		ClearnetIPCounts: map[netip.Addr]int64{ip1: 1, ip2: 1, ip3: 1},
		SortedIPs:        []netip.Addr{ip1, ip2, ip3},
		ClientCounts:     map[string]int64{"Bitcoin Core": 10},
		CoreVersionCount: map[string]int64{"28.x": 10},
	}
	geo := map[netip.Addr]geoHit{
		ip1: {Country: "US", ASN: 15169, Org: "Google"},
		ip2: {Country: "DE", ASN: 24940, Org: "Hetzner"},
		ip3: {Country: "DE", ASN: 0, Org: ""},
	}
	dist := computeNodeDistribution(agg, geo)
	if dist.Unresolved != 0 {
		t.Errorf("country Unresolved = %d, want 0", dist.Unresolved)
	}
	if dist.ASNUnresolved != 1 {
		t.Errorf("ASNUnresolved = %d, want 1", dist.ASNUnresolved)
	}
	if dist.CountryNakamoto.Denominator != 3 {
		t.Errorf("CountryNakamoto.Denominator = %d, want 3", dist.CountryNakamoto.Denominator)
	}
	if dist.ASNNakamoto.Denominator != 2 {
		t.Errorf("ASNNakamoto.Denominator = %d, want 2 (ASN-resolved only)", dist.ASNNakamoto.Denominator)
	}
}

func TestSortedNodeBucketsMergesExistingOther(t *testing.T) {
	counts := map[string]int64{"28.x": 50, "27.x": 30, "Other": 10, "25.x": 5, "24.x": 5}
	got := sortedNodeBuckets(counts, 100, 3)
	otherEntries := 0
	var otherCount int64
	for _, b := range got {
		if b.Label == "Other" {
			otherEntries++
			otherCount += b.Count
		}
	}
	if otherEntries != 1 || otherCount != 20 {
		t.Fatalf("got=%+v, want single Other bucket with count 20", got)
	}
}

func TestMergeJoinIPsRejectsMixedAddressFamilyRange(t *testing.T) {
	ips := []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("2001:db8::1")}
	ranges := []dbipRangeRow{
		{Start: netip.MustParseAddr("10.0.0.0"), End: netip.MustParseAddr("2001:db8::ffff"), Country: "US"},
	}
	hits := mergeJoinIPs(ips, slices.Values(ranges))
	if len(hits) != 0 {
		t.Fatalf("expected mixed IPv4/IPv6 range to be ignored, got %+v", hits)
	}
}

func TestLoadLatestBtcNodesSnapshotNormalizesCountryNames(t *testing.T) {
	store := openTestRiskStore(t)
	snap := BtcNodes{
		AsOf:      "2026-12-24T12:00:00Z",
		Reachable: 100,
		Clearnet:  50,
		Countries: []BtcNodeCountry{
			{Code: "CN", Name: "CN", Count: 20, SharePct: 40},
			{Code: "CZ", Name: "Czechia", Count: 10, SharePct: 20},
		},
	}
	if err := saveBtcNodesSnapshot(context.Background(), store, snap); err != nil {
		t.Fatal(err)
	}
	got, err := loadLatestBtcNodesSnapshot(context.Background(), store)
	if err != nil || got == nil || len(got.Countries) != 2 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if got.Countries[0].Name != "China" || got.Countries[1].Name != "Czech Republic" {
		t.Fatalf("normalized country names = %+v, want China & Czech Republic", got.Countries)
	}
}

func TestBtcNodesGeoErrorPreservesStaleLastSyncAndReportsSnapshotStale(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "bitnodes") {
			_, _ = w.Write([]byte(`{"timestamp":1798156800,"total_nodes":1,"latest_height":970000,"nodes":{"1.1.1.1:8333":[70016,"/Satoshi:28.0.0/",1798156700,1033]}}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	origBit := btcBitnodesLatestURL
	origDBIP := btcDBIPBaseURL
	btcBitnodesLatestURL = srv.URL + "/bitnodes"
	btcDBIPBaseURL = srv.URL + "/dbip"
	defer func() {
		btcBitnodesLatestURL = origBit
		btcDBIPBaseURL = origDBIP
	}()

	t1 := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	curNow := t1.Add(13 * time.Hour) // > 2 * btcNodesRefreshInterval (12h)
	settings := BitcoinConfig{}.settings()
	ns := newBtcNodesSyncer(nil, settings, t.TempDir(), func() time.Time { return curNow })
	prev := &BtcNodes{
		AsOf:      t1.Format(time.RFC3339),
		Reachable: 100,
		Clearnet:  50,
		Countries: []BtcNodeCountry{{Code: "US", Name: "United States of America", Count: 50, SharePct: 100}},
	}
	ns.cached = prev
	ns.lastSync = t1

	nodes, bitErr, geoErr := ns.syncOnce(context.Background())
	if bitErr != "" || geoErr == "" || nodes == nil {
		t.Fatalf("syncOnce got bitErr=%q geoErr=%q nodes=%+v", bitErr, geoErr, nodes)
	}
	if !ns.lastSync.Equal(t1) {
		t.Fatalf("lastSync = %s, want preserved %s when reusing prev snapshot", ns.lastSync, t1)
	}
	if !ns.lastFail.Equal(curNow) {
		t.Fatalf("lastFail = %s, want %s for retry backoff", ns.lastFail, curNow)
	}

	svc := newBitcoinService(&Config{})
	svc.now = func() time.Time { return curNow }
	gotNodes, bitStatus, dbipStatus := ns.get(context.Background(), svc)
	if gotNodes == nil || gotNodes.AsOf != prev.AsOf {
		t.Fatalf("gotNodes = %+v, want prev AsOf %s", gotNodes, prev.AsOf)
	}
	if bitStatus.Status != "stale" || bitStatus.Error != "snapshot_stale" {
		t.Fatalf("bitStatus = %+v, want status=stale error=snapshot_stale", bitStatus)
	}
	if dbipStatus.Status != "stale" {
		t.Fatalf("dbipStatus = %+v, want status=stale", dbipStatus)
	}
}
