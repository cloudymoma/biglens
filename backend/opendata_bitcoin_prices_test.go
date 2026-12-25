package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/civil"
)

func openTestRiskStore(t *testing.T) *riskStore {
	t.Helper()
	s, err := openRiskStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestBtcPriceBootstrapBlockchain(t *testing.T) {
	raw, err := os.ReadFile("testdata/bitcoin/blockchain_market_price.json")
	if err != nil {
		t.Fatal(err)
	}
	bcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(raw)
	}))
	defer bcSrv.Close()

	store := openTestRiskStore(t)
	settings := BitcoinConfig{}.settings()
	settings.Providers["coinbase"] = false
	settings.Providers["kraken"] = false
	syncer := newBtcPriceSyncer(store, settings, func() time.Time {
		return time.Date(2015, 7, 25, 12, 0, 0, 0, time.UTC)
	})
	syncer.blockchainURL = bcSrv.URL

	syncer.touch()
	syncer.syncOnce(context.Background())

	closes := syncer.closes("2010-08-01", "2010-08-31")
	if _, ok := closes["2010-08-17"]; ok {
		t.Errorf("zero-price day before 2010-08-18 should not be stored")
	}
	if closes["2010-08-18"] <= 0 {
		t.Errorf("2010-08-18 close = %v, want > 0", closes["2010-08-18"])
	}
}

func TestBtcPriceBootstrapFallbackCoinMetrics(t *testing.T) {
	cmRaw, err := os.ReadFile("testdata/bitcoin/coinmetrics_asset_metrics.json")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("blockchain_com disabled", func(t *testing.T) {
		var bcCalls int32
		bcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&bcCalls, 1)
			w.WriteHeader(http.StatusOK)
		}))
		defer bcSrv.Close()

		cmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Strip next_page_url so it finishes in one page.
			var page map[string]any
			_ = json.Unmarshal(cmRaw, &page)
			delete(page, "next_page_url")
			delete(page, "next_page_token")
			_ = json.NewEncoder(w).Encode(page)
		}))
		defer cmSrv.Close()

		store := openTestRiskStore(t)
		settings := BitcoinConfig{}.settings()
		settings.Providers["blockchain_com"] = false
		settings.Providers["coinbase"] = false
		settings.Providers["kraken"] = false
		syncer := newBtcPriceSyncer(store, settings, func() time.Time {
			return time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
		})
		syncer.blockchainURL = bcSrv.URL
		syncer.coinmetricsURL = cmSrv.URL

		syncer.touch()
		syncer.syncOnce(context.Background())

		if atomic.LoadInt32(&bcCalls) != 0 {
			t.Errorf("blockchain.com called %d times when disabled", bcCalls)
		}
		closes := syncer.closes("2026-10-01", "2026-10-16")
		if len(closes) == 0 {
			t.Fatal("expected Coin Metrics fallback prices to be stored")
		}
	})

	t.Run("blockchain_com 502", func(t *testing.T) {
		bcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer bcSrv.Close()

		cmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var page map[string]any
			_ = json.Unmarshal(cmRaw, &page)
			delete(page, "next_page_url")
			delete(page, "next_page_token")
			_ = json.NewEncoder(w).Encode(page)
		}))
		defer cmSrv.Close()

		store := openTestRiskStore(t)
		settings := BitcoinConfig{}.settings()
		settings.Providers["coinbase"] = false
		settings.Providers["kraken"] = false
		syncer := newBtcPriceSyncer(store, settings, func() time.Time {
			return time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
		})
		syncer.blockchainURL = bcSrv.URL
		syncer.coinmetricsURL = cmSrv.URL

		syncer.touch()
		syncer.syncOnce(context.Background())

		cov := syncer.priceCoverage()
		if cov.Sources["coinmetrics"] == 0 {
			t.Errorf("expected coinmetrics rows after blockchain.com 502, got %+v", cov.Sources)
		}
	})
}

func TestBtcPriceCoinbasePaging(t *testing.T) {
	var pages int32
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&pages, 1)
		startStr := r.URL.Query().Get("start")
		endStr := r.URL.Query().Get("end")
		startT, err1 := time.Parse(time.RFC3339, startStr)
		endT, err2 := time.Parse(time.RFC3339, endStr)
		if err1 != nil || err2 != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var rows [][]float64
		for d := startT; !d.After(endT); d = d.AddDate(0, 0, 1) {
			rows = append(rows, []float64{float64(d.Unix()), 60000, 62000, 60500, 61000, 1234})
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	defer cbSrv.Close()

	store := openTestRiskStore(t)
	// Pre-seed bootstrap through 2025-06-30 so Coinbase syncs ~470 days (2 pages of <= 300 days).
	seed := []btcPriceDay{
		{Day: "2010-08-18", Close: 0.07, Source: "blockchain_com"},
		{Day: "2025-06-30", Close: 60000, Source: "coinbase"},
	}
	if err := store.upsertBtcPrices(context.Background(), seed, time.Now()); err != nil {
		t.Fatal(err)
	}

	settings := BitcoinConfig{}.settings()
	settings.Providers["blockchain_com"] = false
	settings.Providers["coinmetrics"] = false
	syncer := newBtcPriceSyncer(store, settings, func() time.Time {
		return time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	})
	syncer.coinbaseCandlesURL = cbSrv.URL

	syncer.touch()
	syncer.syncOnce(context.Background())

	if atomic.LoadInt32(&pages) < 2 {
		t.Errorf("Coinbase pages = %d, want >= 2 for >300-day span", pages)
	}
	closes := syncer.closes("2025-07-01", "2026-10-15")
	if len(closes) < 470 {
		t.Errorf("stored closes = %d, want >= 470", len(closes))
	}
}

func TestBtcPriceDailyIncrement(t *testing.T) {
	var lastStart string
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastStart = r.URL.Query().Get("start")
		t0, _ := time.Parse(time.RFC3339, lastStart)
		_ = json.NewEncoder(w).Encode([][]float64{
			{float64(t0.Unix()), 80000, 83000, 81000, 82064, 500},
		})
	}))
	defer cbSrv.Close()

	store := openTestRiskStore(t)
	seed := []btcPriceDay{
		{Day: "2010-08-18", Close: 0.07, Source: "blockchain_com"},
		{Day: "2026-10-14", Close: 81000, Source: "coinbase"},
	}
	if err := store.upsertBtcPrices(context.Background(), seed, time.Now()); err != nil {
		t.Fatal(err)
	}

	settings := BitcoinConfig{}.settings()
	syncer := newBtcPriceSyncer(store, settings, func() time.Time {
		return time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	})
	syncer.coinbaseCandlesURL = cbSrv.URL

	syncer.touch()
	syncer.syncOnce(context.Background())

	if lastStart != "2026-10-15T00:00:00Z" {
		t.Errorf("incremental start = %q, want 2026-10-15T00:00:00Z", lastStart)
	}
	if got := syncer.closes("2026-10-15", "2026-10-15")["2026-10-15"]; got != 82064 {
		t.Errorf("2026-10-15 close = %v, want 82064", got)
	}
}

func TestBtcPriceKrakenFallback(t *testing.T) {
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer cbSrv.Close()

	krRaw, err := os.ReadFile("testdata/bitcoin/kraken_ohlc.json")
	if err != nil {
		t.Fatal(err)
	}
	krSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(krRaw)
	}))
	defer krSrv.Close()

	store := openTestRiskStore(t)
	seed := []btcPriceDay{
		{Day: "2010-08-18", Close: 0.07, Source: "blockchain_com"},
		{Day: "2026-10-05", Close: 62000, Source: "coinbase"},
	}
	if err := store.upsertBtcPrices(context.Background(), seed, time.Now()); err != nil {
		t.Fatal(err)
	}

	settings := BitcoinConfig{}.settings()
	syncer := newBtcPriceSyncer(store, settings, func() time.Time {
		return time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	})
	syncer.coinbaseCandlesURL = cbSrv.URL
	syncer.krakenOHLCURL = krSrv.URL

	syncer.touch()
	syncer.syncOnce(context.Background())

	cov := syncer.priceCoverage()
	if cov.Sources["kraken"] == 0 {
		t.Errorf("expected kraken fallback rows, got sources = %v", cov.Sources)
	}
}

func TestBtcPriceLazyStart(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	store := openTestRiskStore(t)
	syncer := newBtcPriceSyncer(store, BitcoinConfig{}.settings(), time.Now)
	syncer.blockchainURL = srv.URL
	syncer.coinbaseCandlesURL = srv.URL

	// Before touch(), syncOnce must be a no-op.
	syncer.syncOnce(context.Background())
	if atomic.LoadInt32(&calls) != 0 {
		t.Fatalf("calls before touch() = %d, want 0", calls)
	}

	syncer.touch()
	syncer.syncOnce(context.Background())
	if atomic.LoadInt32(&calls) == 0 {
		t.Fatalf("expected HTTP calls after touch()")
	}
}

func TestBtcPriceCoverage(t *testing.T) {
	start := civil.Date{Year: 2010, Month: 8, Day: 18}
	end := civil.Date{Year: 2015, Month: 7, Day: 25}

	t.Run("complete", func(t *testing.T) {
		store := openTestRiskStore(t)
		var rows []btcPriceDay
		for d := start; !d.After(end); d = d.AddDays(1) {
			rows = append(rows, btcPriceDay{Day: d.String(), Close: 100, Source: "blockchain_com"})
		}
		if err := store.upsertBtcPrices(context.Background(), rows, time.Now()); err != nil {
			t.Fatal(err)
		}
		syncer := newBtcPriceSyncer(store, BitcoinConfig{}.settings(), func() time.Time {
			return end.AddDays(1).In(time.UTC)
		})
		cov := syncer.priceCoverage()
		if !cov.Complete || cov.MissingDays != 0 || len(cov.MissingRanges) != 0 {
			t.Errorf("complete coverage = %+v", cov)
		}
	})

	t.Run("missing bootstrap 2010-08-18..2015-07-19", func(t *testing.T) {
		store := openTestRiskStore(t)
		var rows []btcPriceDay
		cbStart := civil.Date{Year: 2015, Month: 7, Day: 20}
		for d := cbStart; !d.After(end); d = d.AddDays(1) {
			rows = append(rows, btcPriceDay{Day: d.String(), Close: 280, Source: "coinbase"})
		}
		if err := store.upsertBtcPrices(context.Background(), rows, time.Now()); err != nil {
			t.Fatal(err)
		}
		syncer := newBtcPriceSyncer(store, BitcoinConfig{}.settings(), func() time.Time {
			return end.AddDays(1).In(time.UTC)
		})
		cov := syncer.priceCoverage()
		if cov.Complete {
			t.Fatalf("expected incomplete when 2010-08-18..2015-07-19 is missing")
		}
		if len(cov.MissingRanges) != 1 || cov.MissingRanges[0].From != "2010-08-18" || cov.MissingRanges[0].To != "2015-07-19" {
			t.Errorf("MissingRanges = %+v, want [2010-08-18..2015-07-19]", cov.MissingRanges)
		}
	})

	t.Run("single missing day", func(t *testing.T) {
		store := openTestRiskStore(t)
		var rows []btcPriceDay
		for d := start; !d.After(end); d = d.AddDays(1) {
			if d.String() == "2013-04-10" {
				continue
			}
			rows = append(rows, btcPriceDay{Day: d.String(), Close: 100, Source: "blockchain_com"})
		}
		if err := store.upsertBtcPrices(context.Background(), rows, time.Now()); err != nil {
			t.Fatal(err)
		}
		syncer := newBtcPriceSyncer(store, BitcoinConfig{}.settings(), func() time.Time {
			return end.AddDays(1).In(time.UTC)
		})
		cov := syncer.priceCoverage()
		if cov.Complete || cov.MissingDays != 1 {
			t.Fatalf("expected 1 missing day, got %+v", cov)
		}
		if len(cov.MissingRanges) != 1 || cov.MissingRanges[0].From != "2013-04-10" || cov.MissingRanges[0].To != "2013-04-10" {
			t.Errorf("MissingRanges = %+v, want [2013-04-10..2013-04-10]", cov.MissingRanges)
		}
	})
}

func TestBtcPriceKrakenFallbackDoesNotStrandOlderGap(t *testing.T) {
	var failCoinbase atomic.Bool
	failCoinbase.Store(true)

	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failCoinbase.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		startT, err1 := time.Parse(time.RFC3339, r.URL.Query().Get("start"))
		endT, err2 := time.Parse(time.RFC3339, r.URL.Query().Get("end"))
		if err1 != nil || err2 != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var rows [][]float64
		for d := startT; !d.After(endT); d = d.AddDate(0, 0, 1) {
			rows = append(rows, []float64{float64(d.Unix()), 280, 295, 285, 290, 1000})
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	defer cbSrv.Close()

	// Simulate Kraken's trailing-window cap: only returns 2015-07-26..2015-07-29,
	// leaving 2015-07-21..2015-07-25 missing on tick 1.
	krSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ohlc [][]any
		for day := 26; day <= 29; day++ {
			ts := time.Date(2015, 7, day, 0, 0, 0, 0, time.UTC).Unix()
			ohlc = append(ohlc, []any{ts, "285.0", "295.0", "280.0", "290.0", "288.0", "500.0", 100})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":  []string{},
			"result": map[string]any{"XXBTZUSD": ohlc, "last": 0},
		})
	}))
	defer krSrv.Close()

	store := openTestRiskStore(t)
	var seed []btcPriceDay
	bootStart := civil.Date{Year: 2010, Month: 8, Day: 18}
	bootEnd := civil.Date{Year: 2015, Month: 7, Day: 19}
	for d := bootStart; !d.After(bootEnd); d = d.AddDays(1) {
		seed = append(seed, btcPriceDay{Day: d.String(), Close: 100, Source: "blockchain_com"})
	}
	seed = append(seed, btcPriceDay{Day: "2015-07-20", Close: 280, Source: "coinbase"})
	if err := store.upsertBtcPrices(context.Background(), seed, time.Now()); err != nil {
		t.Fatal(err)
	}

	settings := BitcoinConfig{}.settings()
	settings.Providers["blockchain_com"] = false
	settings.Providers["coinmetrics"] = false
	syncer := newBtcPriceSyncer(store, settings, func() time.Time {
		return time.Date(2015, 7, 30, 12, 0, 0, 0, time.UTC)
	})
	syncer.coinbaseCandlesURL = cbSrv.URL
	syncer.krakenOHLCURL = krSrv.URL
	syncer.touch()

	// Tick 1: Coinbase fails, Kraken fills trailing 2015-07-26..2015-07-29, leaving 2015-07-21..2015-07-25 open.
	syncer.syncOnce(context.Background())
	if cov := syncer.priceCoverage(); cov.Complete {
		t.Fatalf("expected coverage incomplete after trailing-only Kraken fallback, got %+v", cov)
	}

	// Tick 2: Coinbase recovers and must backfill the stranded 2015-07-21..2015-07-25 gap.
	failCoinbase.Store(false)
	syncer.syncOnce(context.Background())

	cov := syncer.priceCoverage()
	if !cov.Complete {
		t.Fatalf("expected complete price coverage after Coinbase recovery, got missing=%d ranges=%+v", cov.MissingDays, cov.MissingRanges)
	}
}

func TestBtcPriceCoinMetricsBootstrapPage2Retry(t *testing.T) {
	var failPage2 atomic.Bool
	failPage2.Store(true)

	var cmURL string
	cmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			if failPage2.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			var data []map[string]string
			s := civil.Date{Year: 2013, Month: 1, Day: 1}
			e := civil.Date{Year: 2015, Month: 7, Day: 19}
			for d := s; !d.After(e); d = d.AddDays(1) {
				data = append(data, map[string]string{"time": d.String() + "T00:00:00.000000000Z", "PriceUSD": "250.0"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var data []map[string]string
		s := civil.Date{Year: 2010, Month: 8, Day: 18}
		e := civil.Date{Year: 2012, Month: 12, Day: 31}
		for d := s; !d.After(e); d = d.AddDays(1) {
			data = append(data, map[string]string{"time": d.String() + "T00:00:00.000000000Z", "PriceUSD": "10.0"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":          data,
			"next_page_url": cmURL + "?page=2",
		})
	}))
	defer cmSrv.Close()
	cmURL = cmSrv.URL

	store := openTestRiskStore(t)
	settings := BitcoinConfig{}.settings()
	settings.Providers["blockchain_com"] = false
	settings.Providers["coinbase"] = false
	settings.Providers["kraken"] = false
	syncer := newBtcPriceSyncer(store, settings, func() time.Time {
		return time.Date(2015, 7, 20, 12, 0, 0, 0, time.UTC)
	})
	syncer.coinmetricsURL = cmSrv.URL
	syncer.touch()

	// Tick 1: CoinMetrics page 1 succeeds, page 2 returns 502.
	syncer.syncOnce(context.Background())
	if cov := syncer.priceCoverage(); cov.Complete {
		t.Fatalf("expected incomplete coverage when CoinMetrics page 2 failed")
	}

	// Tick 2: CoinMetrics page 2 recovers; bootstrap must retry and reach full 2010-08-18..2015-07-19 coverage.
	failPage2.Store(false)
	syncer.syncOnce(context.Background())

	cov := syncer.priceCoverage()
	if !cov.Complete {
		t.Fatalf("expected complete bootstrap coverage after page 2 retry, got missing=%d ranges=%+v", cov.MissingDays, cov.MissingRanges)
	}
}

func TestFloatParsersRejectNonFinite(t *testing.T) {
	nonFinite := []string{"NaN", "Inf", "-Inf", "infinity", "+Inf", "NaN "}
	for _, s := range nonFinite {
		if v, ok := parseBtcFloat(s); ok {
			t.Errorf("parseBtcFloat(%q) = %v, true; want rejected", s, v)
		}
		if p := parseCMFloat(s); p != nil {
			t.Errorf("parseCMFloat(%q) = %v, want nil", s, *p)
		}
		if p := parseCMInt(s); p != nil {
			t.Errorf("parseCMInt(%q) = %v, want nil", s, *p)
		}
		if p := parseAnyFloat(s); p != nil {
			t.Errorf("parseAnyFloat(%q) = %v, want nil", s, *p)
		}
		if n := parseMempoolFlexInt64(s); n != 0 {
			t.Errorf("parseMempoolFlexInt64(%q) = %d, want 0", s, n)
		}
		if p := stableParseDecimal(s); p != nil {
			t.Errorf("stableParseDecimal(%q) = %v, want nil", s, *p)
		}
	}

	for _, f := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if p := parseAnyFloat(f); p != nil {
			t.Errorf("parseAnyFloat(%v) = %v, want nil", f, *p)
		}
		if n := parseMempoolFlexInt64(f); n != 0 {
			t.Errorf("parseMempoolFlexInt64(%v) = %d, want 0", f, n)
		}
	}

	// CoinMetrics bootstrap price parser in opendata_bitcoin_prices.go must skip non-finite PriceUSD rows.
	cmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{
				{"time": "2010-08-18T00:00:00Z", "PriceUSD": "Inf"},
				{"time": "2010-08-19T00:00:00Z", "PriceUSD": "-Inf"},
				{"time": "2010-08-20T00:00:00Z", "PriceUSD": "NaN"},
				{"time": "2010-08-21T00:00:00Z", "PriceUSD": "infinity"},
				{"time": "2010-08-22T00:00:00Z", "PriceUSD": "0.07"},
			},
		})
	}))
	defer cmSrv.Close()

	store := openTestRiskStore(t)
	syncer := newBtcPriceSyncer(store, BitcoinConfig{}.settings(), time.Now)
	syncer.coinmetricsURL = cmSrv.URL
	got := syncer.fetchCoinMetricsBootstrap(context.Background(), "")
	if len(got) != 1 || got[0].Day != "2010-08-22" || math.Abs(got[0].Close-0.07) > 1e-9 {
		t.Fatalf("fetchCoinMetricsBootstrap = %+v, want only valid day 2010-08-22 (non-finite rejected)", got)
	}

	// Coinbase spot fetcher (ETH-USD in opendata_crypto_handlers.go) must reject non-finite amounts.
	for _, s := range nonFinite {
		spotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"amount": s}})
		}))
		spot, err := fetchSpotURL(context.Background(), spotSrv.URL)
		spotSrv.Close()
		if err == nil || spot != nil {
			t.Errorf("fetchSpotURL(%q) = (%+v, %v), want error and nil", s, spot, err)
		}
	}
}

func TestBtcPriceFailureBackoffAndOnSynced(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	store := openTestRiskStore(t)
	settings := BitcoinConfig{}.settings()
	syncer := newBtcPriceSyncer(store, settings, func() time.Time { return now })
	syncer.blockchainURL = srv.URL
	syncer.coinmetricsURL = srv.URL
	syncer.coinbaseCandlesURL = srv.URL
	syncer.krakenOHLCURL = srv.URL

	syncer.touch()
	syncer.syncOnce(context.Background())
	firstHits := hits.Load()
	if firstHits == 0 {
		t.Fatal("expected initial syncOnce to attempt upstream")
	}

	// Within 10 minutes of a failed attempt, touchAsync must back off instead of hammering upstream.
	now = now.Add(5 * time.Minute)
	syncer.touchAsync()
	time.Sleep(30 * time.Millisecond)
	if got := hits.Load(); got != firstHits {
		t.Fatalf("touchAsync within 10m failure backoff fired upstream: hits=%d, want %d", got, firstHits)
	}

	// onSynced fires when new rows are written.
	var synced atomic.Int32
	syncer.onSynced = func(context.Context) { synced.Add(1) }
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]any{[]float64{float64(time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC).Unix()), 88000, 90000, 89000, 89500, 1000}})
	}))
	defer okSrv.Close()
	syncer.coinbaseCandlesURL = okSrv.URL
	syncer.syncOnce(context.Background())
	if synced.Load() != 1 {
		t.Fatalf("onSynced count = %d, want 1", synced.Load())
	}
}

func TestBtcCoinMetricsBootstrapRejectsCrossHostNextPage(t *testing.T) {
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"time": "2010-08-19T00:00:00Z", "PriceUSD": "99999"}},
		})
	}))
	defer evilSrv.Close()

	cmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":          []map[string]string{{"time": "2010-08-18T00:00:00Z", "PriceUSD": "0.07"}},
			"next_page_url": evilSrv.URL + "/steal",
		})
	}))
	defer cmSrv.Close()

	store := openTestRiskStore(t)
	syncer := newBtcPriceSyncer(store, BitcoinConfig{}.settings(), time.Now)
	syncer.coinmetricsURL = cmSrv.URL
	got := syncer.fetchCoinMetricsBootstrap(context.Background(), "")
	if evilHits.Load() != 0 {
		t.Fatalf("cross-host next_page_url was followed (%d hits)", evilHits.Load())
	}
	if len(got) != 0 {
		t.Fatalf("got = %+v, want nil when next_page_url is rejected", got)
	}
}

func TestDatedIndicatorsResetAcrossCalendarGapsAndStatusMerge(t *testing.T) {
	dates := []string{"2026-01-01", "2026-01-02", "2026-01-10", "2026-01-11", "2026-01-12"}
	vals := []float64{100, 110, 120, 130, 140}
	sma := smaSeriesDated(dates, vals, 3)
	if sma[2] != nil || sma[3] != nil {
		t.Fatalf("expected SMA3 nil across 8-day calendar gap, got sma[2]=%v sma[3]=%v", sma[2], sma[3])
	}
	if sma[4] == nil || math.Abs(*sma[4]-130) > 1e-9 {
		t.Fatalf("sma[4] = %v, want 130", sma[4])
	}

	rv := realizedVolDated(dates, vals, 2)
	if rv[2] != nil || rv[3] != nil {
		t.Fatalf("expected realizedVol nil across calendar gap, got rv[2]=%v rv[3]=%v", rv[2], rv[3])
	}
	if rv[4] == nil || *rv[4] <= 0 {
		t.Fatalf("expected positive realizedVol after contiguous window, got %v", rv[4])
	}

	if got := okxEnvelopeErrCode("50011"); got != "rate_limited" {
		t.Fatalf("okxEnvelopeErrCode(50011) = %q, want rate_limited", got)
	}

	a := SourceStatus{ID: "mempool", Status: "ok", AsOf: "2026-01-02T00:00:00Z"}
	b := SourceStatus{ID: "mempool", Status: "error", Error: "rate_limited", AsOf: "2026-01-01T00:00:00Z"}
	def := btcProviderDef{ID: "mempool", Label: "mempool.space"}
	if m1, m2 := mergeBtcSourceStatuses(def, a, b), mergeBtcSourceStatuses(def, b, a); m1.Status != "stale" || m2.Status != "stale" || m1.Error != m2.Error {
		t.Fatalf("mergeBtcSourceStatuses order-dependent: m1=%+v m2=%+v", m1, m2)
	}
	if c1, c2 := combineCGSourceStatus(a, b), combineCGSourceStatus(b, a); c1.Status != "stale" || c2.Status != "stale" || c1.Error != c2.Error {
		t.Fatalf("combineCGSourceStatus order-dependent: c1=%+v c2=%+v", c1, c2)
	}
}

func TestPriceSyncColdStartDoesNotSkipCoinbaseOrPersistToday(t *testing.T) {
	bcHits, cbHits := 0, 0
	bcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bcHits++
		_, _ = w.Write([]byte(`{"values":[
			{"x":1282089600,"y":0.07},
			{"x":1437264000,"y":276.74},
			{"x":1437350400,"y":280.00},
			{"x":1795478400,"y":60500.00}
		]}`))
	}))
	defer bcSrv.Close()
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cbHits++
		_, _ = w.Write([]byte(`[
			[1437350400,275.0,285.0,278.0,280.5,1234.5],
			[1795478400,60000.0,61000.0,60100.0,60500.0,100.0]
		]`))
	}))
	defer cbSrv.Close()

	settings := BitcoinConfig{}.settings()
	now := func() time.Time { return time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC) }
	syncer := newBtcPriceSyncer(nil, settings, now)
	syncer.blockchainURL = bcSrv.URL
	syncer.coinbaseCandlesURL = cbSrv.URL
	syncer.touch()
	syncer.syncOnce(context.Background())

	if bcHits == 0 || cbHits == 0 {
		t.Fatalf("expected both blockchain.com (%d) and coinbase (%d) to be called", bcHits, cbHits)
	}
	if r, ok := syncer.byDay["2026-11-24"]; ok {
		t.Fatalf("today's incomplete candle should not be persisted: %+v", r)
	}
	r20 := syncer.byDay["2015-07-20"]
	if r20.Source != "coinbase" || r20.High == nil || *r20.High != 285.0 {
		t.Fatalf("2015-07-20 should be Coinbase OHLCV, got %+v", r20)
	}
}

func TestPriceSyncEnsureLoadedAndPutRowsRespectDBErrors(t *testing.T) {
	var httpHits atomic.Int32
	var onSyncedCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		_, _ = w.Write([]byte(`{"values":[{"x":1282089600,"y":0.07}]}`))
	}))
	defer srv.Close()

	store := openTestRiskStore(t)
	_ = store.Close()
	syncer := newBtcPriceSyncer(store, BitcoinConfig{}.settings(), time.Now)
	syncer.blockchainURL = srv.URL
	syncer.coinbaseCandlesURL = srv.URL
	syncer.onSynced = func(context.Context) { onSyncedCalls.Add(1) }

	if syncer.ensureLoaded(context.Background()) {
		t.Fatal("ensureLoaded returned true despite DB read error")
	}
	if syncer.loaded {
		t.Fatal("ensureLoaded latched loaded=true despite DB read error")
	}
	syncer.touch()
	syncer.syncOnce(context.Background())
	if httpHits.Load() != 0 {
		t.Fatalf("syncOnce made %d HTTP calls after ensureLoaded DB error, want 0", httpHits.Load())
	}
	if syncer.putRows(context.Background(), []btcPriceDay{{Day: "2026-10-01", Close: 60000, Source: "coinbase"}}) {
		t.Fatal("putRows returned true despite DB upsert error")
	}
	if _, ok := syncer.byDay["2026-10-01"]; ok {
		t.Fatal("putRows mutated in-memory map despite DB upsert error")
	}
	// Even if already loaded, a failed upsert must not trigger onSynced.
	syncer.loaded = true
	syncer.settings.Providers["coinbase"] = false
	syncer.settings.Providers["kraken"] = false
	syncer.settings.Providers["coinmetrics"] = false
	syncer.syncOnce(context.Background())
	if onSyncedCalls.Load() != 0 {
		t.Fatalf("onSynced called %d times despite DB upsert error, want 0", onSyncedCalls.Load())
	}
}

func TestPriceSyncKrakenOnlyColdStartDoesNotGap2015ToRecent(t *testing.T) {
	bcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"values":[
			{"x":1282089600,"y":0.07},
			{"x":1437264000,"y":276.74},
			{"x":1577836800,"y":7200.00},
			{"x":1795392000,"y":60000.00}
		]}`))
	}))
	defer bcSrv.Close()
	krSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":[],"result":{"XXBTZUSD":[[1795392000,"59500","60500","59000","60100","60000","120.5",50]],"last":0}}`))
	}))
	defer krSrv.Close()

	settings := BitcoinConfig{}.settings()
	settings.Providers["coinbase"] = false
	settings.Providers["kraken"] = true
	settings.Providers["blockchain_com"] = true
	settings.Providers["coinmetrics"] = false

	now := func() time.Time { return time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC) }
	syncer := newBtcPriceSyncer(nil, settings, now)
	syncer.blockchainURL = bcSrv.URL
	syncer.krakenOHLCURL = krSrv.URL
	syncer.touch()
	syncer.syncOnce(context.Background())

	if r, ok := syncer.byDay["2020-01-01"]; !ok || r.Close != 7200.0 {
		t.Fatalf("2020-01-01 missing when coinbase disabled + kraken enabled: %+v", r)
	}
	if r, ok := syncer.byDay["2026-11-23"]; !ok || r.Source != "kraken" || r.Close != 60100.0 {
		t.Fatalf("2026-11-23 should be upgraded to kraken OHLCV, got %+v", r)
	}
}
