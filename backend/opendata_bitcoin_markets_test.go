package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type marketsTestUpstream struct {
	server         *httptest.Server
	binanceStatus  atomic.Int32
	okxStatus      atomic.Int32
	coinbaseStatus atomic.Int32
	krakenStatus   atomic.Int32
	hlStatus       atomic.Int32
	deribitStatus  atomic.Int32
	cgStatus       atomic.Int32
	cftcStatus     atomic.Int32
	marketCalls    atomic.Int32
	prevFapi       string
	prevDapi       string
	prevOKX        string
	prevCDE        string
	prevKraken     string
	prevHL         string
	prevDeribit    string
	prevCGBitcoin  string
	prevCGTickers  string
	prevCGDeriv    string
	prevCFTC       string
}

func startMarketsTestUpstream(t *testing.T) *marketsTestUpstream {
	t.Helper()
	resetBtcCGRateLimitForTest()

	readFix := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", "bitcoin", name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		return b
	}

	bnFapiTicker := readFix("binance_fapi_ticker24h.json")
	bnFapiOI := readFix("binance_fapi_oi.json")
	bnFapiPrem := readFix("binance_fapi_premium.json")
	bnDapiTicker := readFix("binance_dapi_ticker24h.json")
	bnDapiOI := readFix("binance_dapi_oi.json")
	okxTicker := readFix("okx_swap_ticker.json")
	okxOI := readFix("okx_swap_oi.json")
	okxFund := readFix("okx_swap_funding.json")
	okxRubik := []byte(`{"code":"0","data":[["1760572800000","3463070000","5684230000"],["1760659200000","3510000000","5820000000"]]}`)
	cbCDE := readFix("coinbase_cde_bip.json")
	krTickers := readFix("kraken_futures_tickers.json")
	hlMeta := readFix("hyperliquid_meta_and_ctx.json")
	dbPerp := readFix("deribit_perp_ticker.json")
	dbFut := readFix("deribit_futures_summary.json")
	dbDVOL := readFix("deribit_dvol.json")
	cgBtc := readFix("coingecko_bitcoin.json")
	cgSpot := readFix("coingecko_tickers_curated.json")
	cgDeriv := readFix("coingecko_derivatives.json")
	cftcRows := readFix("cftc_tff_btc.json")

	up := &marketsTestUpstream{}
	up.binanceStatus.Store(http.StatusOK)
	up.okxStatus.Store(http.StatusOK)
	up.coinbaseStatus.Store(http.StatusOK)
	up.krakenStatus.Store(http.StatusOK)
	up.hlStatus.Store(http.StatusOK)
	up.deribitStatus.Store(http.StatusOK)
	up.cgStatus.Store(http.StatusOK)
	up.cftcStatus.Store(http.StatusOK)

	up.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.marketCalls.Add(1)
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/fapi/"):
			if st := int(up.binanceStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			switch {
			case strings.HasSuffix(p, "/ticker/24hr"):
				_, _ = w.Write(bnFapiTicker)
			case strings.HasSuffix(p, "/openInterest"):
				_, _ = w.Write(bnFapiOI)
			case strings.HasSuffix(p, "/premiumIndex"):
				_, _ = w.Write(bnFapiPrem)
			}
		case strings.HasPrefix(p, "/dapi/"):
			if st := int(up.binanceStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			switch {
			case strings.HasSuffix(p, "/ticker/24hr"):
				_, _ = w.Write(bnDapiTicker)
			case strings.HasSuffix(p, "/openInterest"):
				_, _ = w.Write(bnDapiOI)
			}
		case strings.HasPrefix(p, "/api/v5/"):
			if st := int(up.okxStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			switch {
			case strings.Contains(p, "/market/ticker"):
				_, _ = w.Write(okxTicker)
			case strings.Contains(p, "/public/open-interest"):
				_, _ = w.Write(okxOI)
			case strings.Contains(p, "/public/funding-rate"):
				_, _ = w.Write(okxFund)
			case strings.Contains(p, "/rubik/"):
				_, _ = w.Write(okxRubik)
			}
		case strings.Contains(p, "/market/products"):
			if st := int(up.coinbaseStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			_, _ = w.Write(cbCDE)
		case strings.Contains(p, "/derivatives/api/v3/tickers"):
			if st := int(up.krakenStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			_, _ = w.Write(krTickers)
		case strings.HasSuffix(p, "/hl/info"):
			if st := int(up.hlStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			_, _ = w.Write(hlMeta)
		case strings.HasPrefix(p, "/public/"):
			if st := int(up.deribitStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			switch {
			case strings.Contains(p, "ticker"):
				_, _ = w.Write(dbPerp)
			case strings.Contains(p, "get_book_summary_by_currency"):
				_, _ = w.Write(dbFut)
			case strings.Contains(p, "get_volatility_index_data"):
				_, _ = w.Write(dbDVOL)
			}
		case strings.HasPrefix(p, "/cg/"):
			if st := int(up.cgStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			switch {
			case strings.HasSuffix(p, "/coins/bitcoin"):
				_, _ = w.Write(cgBtc)
			case strings.HasSuffix(p, "/coins/bitcoin/tickers"):
				_, _ = w.Write(cgSpot)
			case strings.HasSuffix(p, "/derivatives"):
				_, _ = w.Write(cgDeriv)
			}
		case strings.HasSuffix(p, "/cftc"):
			if st := int(up.cftcStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			_, _ = w.Write(cftcRows)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	up.prevFapi = btcBinanceFapiBaseURL
	up.prevDapi = btcBinanceDapiBaseURL
	up.prevOKX = btcOKXBaseURL
	up.prevCDE = btcCoinbaseCDEProductsURL
	up.prevKraken = btcKrakenFuturesTickURL
	up.prevHL = btcHyperliquidInfoURL
	up.prevDeribit = btcDeribitBaseURL
	up.prevCGBitcoin = btcCGBitcoinURL
	up.prevCGTickers = btcCGTickersBaseURL
	up.prevCGDeriv = btcCGDerivativesURL
	up.prevCFTC = btcCFTCTFFBaseURL

	u := up.server.URL
	btcBinanceFapiBaseURL = u
	btcBinanceDapiBaseURL = u
	btcOKXBaseURL = u
	btcCoinbaseCDEProductsURL = u + "/api/v3/brokerage/market/products?product_type=FUTURE"
	btcKrakenFuturesTickURL = u + "/derivatives/api/v3/tickers"
	btcHyperliquidInfoURL = u + "/hl/info"
	btcDeribitBaseURL = u
	btcCGBitcoinURL = u + "/cg/coins/bitcoin"
	btcCGTickersBaseURL = u + "/cg/coins/bitcoin/tickers"
	btcCGDerivativesURL = u + "/cg/derivatives"
	btcCFTCTFFBaseURL = u + "/cftc"

	t.Cleanup(func() {
		up.server.Close()
		btcBinanceFapiBaseURL = up.prevFapi
		btcBinanceDapiBaseURL = up.prevDapi
		btcOKXBaseURL = up.prevOKX
		btcCoinbaseCDEProductsURL = up.prevCDE
		btcKrakenFuturesTickURL = up.prevKraken
		btcHyperliquidInfoURL = up.prevHL
		btcDeribitBaseURL = up.prevDeribit
		btcCGBitcoinURL = up.prevCGBitcoin
		btcCGTickersBaseURL = up.prevCGTickers
		btcCGDerivativesURL = up.prevCGDeriv
		btcCFTCTFFBaseURL = up.prevCFTC
		resetBtcCGRateLimitForTest()
	})
	return up
}

func TestMarketsRatios(t *testing.T) {
	// Curated spot $3.6 B / derivatives $23.4 B -> 6.5x; all-reported 121.2 / 27.39 -> 4.42x.
	curatedSpot := btcFloatPtr(3_600_000_000.0)
	curatedDeriv := btcFloatPtr(23_400_000_000.0)
	allSpot := btcFloatPtr(27_390_000_000.0)
	allDeriv := btcFloatPtr(121_200_000_000.0)

	got := computeMarketsRatios(curatedSpot, curatedDeriv, allSpot, allDeriv, []BtcVenueRatio{
		{Venue: "binance", Spot24hUSD: 1_620_000_000, Deriv24hUSD: 10_966_095_175, Ratio: btcFloatPtr(10_966_095_175.0 / 1_620_000_000.0)},
	}, nil)

	if got.MajorDerivSpot == nil || math.Abs(*got.MajorDerivSpot-6.5) > 1e-6 {
		t.Errorf("MajorDerivSpot = %v, want 6.5", got.MajorDerivSpot)
	}
	if got.AllReportedDerivSpot == nil || math.Abs(*got.AllReportedDerivSpot-4.4249726) > 0.01 {
		t.Errorf("AllReportedDerivSpot = %v, want ~4.42", got.AllReportedDerivSpot)
	}
	if !got.AllReportedUnverified {
		t.Error("AllReportedUnverified = false, want true")
	}
	if len(got.PerVenue) != 1 || got.PerVenue[0].Venue != "binance" {
		t.Errorf("PerVenue = %+v, want binance entry", got.PerVenue)
	}
}

func TestMarketsBinanceViaCoinGecko(t *testing.T) {
	up := startMarketsTestUpstream(t)
	// Simulate US deployment region: Binance fapi/dapi return HTTP 451 (D13).
	up.binanceStatus.Store(http.StatusUnavailableForLegalReasons)

	h := newTestBitcoinHandler(t)
	h.btc.now = func() time.Time { return time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC) }

	req := httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil)
	rec := httptest.NewRecorder()
	h.BitcoinMarkets(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var data BtcMarketsData
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("unmarshal BtcMarketsData: %v", err)
	}

	var bnRow *BtcVenueRow
	for i := range data.Venues {
		if data.Venues[i].Venue == "binance" {
			bnRow = &data.Venues[i]
			break
		}
	}
	if bnRow == nil {
		t.Fatal("missing binance row in Venues")
	}
	if len(bnRow.Sources) == 0 || bnRow.Sources[0].Via != "coingecko" || bnRow.Sources[0].Status != "ok" {
		t.Errorf("binance row Sources = %+v, want Via=coingecko Status=ok", bnRow.Sources)
	}
	if bnRow.Deriv24hUSD == nil || *bnRow.Deriv24hUSD <= 0 {
		t.Errorf("binance Deriv24hUSD = %v, want > 0 from CoinGecko fallback", bnRow.Deriv24hUSD)
	}
	if bnRow.OIUSD == nil || *bnRow.OIUSD <= 0 {
		t.Errorf("binance OIUSD = %v, want > 0 from CoinGecko fallback", bnRow.OIUSD)
	}
	if data.Ratios.MajorDerivSpot == nil || *data.Ratios.MajorDerivSpot <= 0 {
		t.Errorf("MajorDerivSpot = %v, want > 0", data.Ratios.MajorDerivSpot)
	}
	if len(data.OIShares) == 0 {
		t.Error("expected non-empty OIShares")
	}
	var foundTopBadge bool
	for _, src := range data.Sources {
		if src.ID == "binance" {
			foundTopBadge = true
			if src.Via != "coingecko" {
				t.Errorf("top-level binance source badge Via = %q, want coingecko", src.Via)
			}
		}
	}
	if !foundTopBadge {
		t.Error("missing binance in top-level Sources")
	}
}

func TestMarketsCoinGeckoDown(t *testing.T) {
	up := startMarketsTestUpstream(t)
	up.binanceStatus.Store(http.StatusUnavailableForLegalReasons)

	h := newTestBitcoinHandler(t)
	h.btc.now = func() time.Time { return time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC) }

	// 1. Warm lastGood while CoinGecko is up.
	rec1 := httptest.NewRecorder()
	h.BitcoinMarkets(rec1, httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("warm status = %d", rec1.Code)
	}

	// 2. Clear TTL cache so all sources re-fetch, then make CoinGecko return 429.
	h.cache = NewCache(5 * time.Minute)
	resetBtcCGRateLimitForTest()
	up.cgStatus.Store(http.StatusTooManyRequests)

	rec2 := httptest.NewRecorder()
	h.BitcoinMarkets(rec2, httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("degraded status = %d", rec2.Code)
	}

	var data BtcMarketsData
	if err := json.Unmarshal(rec2.Body.Bytes(), &data); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// Spot, fallback rows (binance, bybit) and ratios are served from last-good with stale: true;
	// direct-venue rows (okx, coinbase, kraken, hyperliquid, deribit) stay live ("ok").
	if data.Ratios.MajorDerivSpot == nil || data.Ratios.AllReportedDerivSpot == nil {
		t.Fatalf("expected ratios from last-good, got %+v", data.Ratios)
	}
	var cgStale bool
	for _, s := range data.Sources {
		if s.ID == "coingecko" && s.Status == "stale" {
			cgStale = true
		}
	}
	if !cgStale {
		t.Errorf("expected coingecko source status = stale, got %+v", data.Sources)
	}

	for _, r := range data.Venues {
		switch r.Venue {
		case "binance", "bybit":
			if r.Deriv24hUSD == nil || *r.Deriv24hUSD <= 0 {
				t.Errorf("%s fallback Deriv24hUSD = %v, want last-good", r.Venue, r.Deriv24hUSD)
			}
			if len(r.Sources) == 0 || r.Sources[0].Status != "stale" {
				t.Errorf("%s fallback Sources[0] = %+v, want Status=stale", r.Venue, r.Sources)
			}
		case "okx", "coinbase", "kraken", "hyperliquid", "deribit":
			if len(r.Sources) == 0 || r.Sources[0].Status != "ok" {
				t.Errorf("%s direct Sources[0] = %+v, want live Status=ok", r.Venue, r.Sources)
			}
		}
		if r.Venue == "binance" || r.Venue == "okx" || r.Venue == "coinbase" || r.Venue == "kraken" || r.Venue == "bybit" {
			if r.Spot24hUSD == nil || *r.Spot24hUSD <= 0 {
				t.Errorf("%s Spot24hUSD = %v, want last-good spot", r.Venue, r.Spot24hUSD)
			}
		}
	}
}

func TestMarketsShares(t *testing.T) {
	_ = startMarketsTestUpstream(t)
	h := newTestBitcoinHandler(t)
	h.btc.now = func() time.Time { return time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC) }

	rec := httptest.NewRecorder()
	h.BitcoinMarkets(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	var data BtcMarketsData
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if data.DEXSharePct == nil || *data.DEXSharePct <= 0 || *data.DEXSharePct >= 100 {
		t.Fatalf("DEXSharePct = %v, want in (0, 100)", data.DEXSharePct)
	}
	if data.USRegulatedSharePct == nil || *data.USRegulatedSharePct <= 0 || *data.USRegulatedSharePct >= 100 {
		t.Fatalf("USRegulatedSharePct = %v, want in (0, 100)", data.USRegulatedSharePct)
	}
	if data.OIToMcapPct == nil || *data.OIToMcapPct <= 0 {
		t.Fatalf("OIToMcapPct = %v, want > 0", data.OIToMcapPct)
	}

	// Verify DEX share = Hyperliquid OI / perp OI excl CME.
	var hlOI, perpExclCME, cmeOI float64
	for _, r := range data.Venues {
		if r.OIUSD == nil {
			continue
		}
		if r.Venue == "cme" {
			if !r.Weekly {
				t.Error("CME row must have Weekly = true")
			}
			cmeOI = *r.OIUSD
		} else {
			perpExclCME += *r.OIUSD
		}
		if r.Venue == "hyperliquid" {
			hlOI = *r.OIUSD
		}
	}
	wantDEX := (hlOI / perpExclCME) * 100.0
	if math.Abs(*data.DEXSharePct-wantDEX) > 1e-4 {
		t.Errorf("DEXSharePct = %f, want %f", *data.DEXSharePct, wantDEX)
	}
	if cmeOI <= 0 {
		t.Errorf("cmeOI = %f, want > 0 from CFTC weekly report", cmeOI)
	}
	// US-regulated share includes CME + Coinbase CDE OI.
	totalOI := perpExclCME + cmeOI
	minUSReg := (cmeOI / totalOI) * 100.0
	if *data.USRegulatedSharePct <= minUSReg {
		t.Errorf("USRegulatedSharePct = %f, want > CME-only %f (includes Coinbase CDE)", *data.USRegulatedSharePct, minUSReg)
	}
}

func TestMarketsPartial(t *testing.T) {
	up := startMarketsTestUpstream(t)
	// Make Kraken Futures fail with 500.
	up.krakenStatus.Store(http.StatusInternalServerError)

	h := newTestBitcoinHandler(t)
	h.btc.now = func() time.Time { return time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC) }

	rec := httptest.NewRecorder()
	h.BitcoinMarkets(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var data BtcMarketsData
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	var krRow *BtcVenueRow
	for i := range data.Venues {
		if data.Venues[i].Venue == "kraken" {
			krRow = &data.Venues[i]
			break
		}
	}
	if krRow == nil {
		t.Fatal("missing kraken row")
	}
	if len(krRow.Sources) == 0 || krRow.Sources[0].Status != "error" {
		t.Errorf("kraken Sources[0] = %+v, want Status=error", krRow.Sources)
	}
	if krRow.Deriv24hUSD != nil {
		t.Errorf("kraken Deriv24hUSD = %v, want nil when direct fails", krRow.Deriv24hUSD)
	}
	if data.Ratios.MajorDerivSpot == nil || *data.Ratios.MajorDerivSpot <= 0 {
		t.Errorf("MajorDerivSpot = %v, want computed over remaining venues", data.Ratios.MajorDerivSpot)
	}
	if !strings.Contains(data.Ratios.Note, "kraken") {
		t.Errorf("Ratios.Note = %q, want note mentioning kraken", data.Ratios.Note)
	}
}

func TestBtcMarketDailySnapshot(t *testing.T) {
	up := startMarketsTestUpstream(t)
	store, err := openRiskStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	h := newTestBitcoinHandler(t)
	h.btc.store = store
	seed := []btcPriceDay{{Day: "2010-08-18", Close: 0.07, Source: "blockchain_com"}}
	for i := 35; i >= 1; i-- {
		d := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -i).Format("2006-01-02")
		px := 75000.0 + float64(35-i)*100.0
		if i%2 == 0 {
			px += 300.0
		}
		seed = append(seed, btcPriceDay{Day: d, Close: px, Source: "coinbase"})
	}
	h.btc.prices.putRows(context.Background(), seed)
	h.btc.prices.lastSync = time.Now()

	// 1. Before 00:30 UTC -> no snapshot written.
	curNow := time.Date(2026, 10, 17, 0, 15, 0, 0, time.UTC)
	h.btc.now = func() time.Time { return curNow }
	h.btc.prices.now = func() time.Time { return curNow }
	snap := newBtcMarketSnapshotter(h, store, func() time.Time { return curNow })
	snap.syncOnce(context.Background())

	rows, err := store.loadBtcMarketDaily(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows before 00:30 UTC = %d, want 0", len(rows))
	}

	// 2. At 00:35 UTC -> writes one row for 2026-10-17.
	curNow = time.Date(2026, 10, 17, 0, 35, 0, 0, time.UTC)
	snap.syncOnce(context.Background())
	rows, err = store.loadBtcMarketDaily(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Date != "2026-10-17" {
		t.Fatalf("rows after 00:35 UTC = %+v, want 1 row for 2026-10-17", rows)
	}
	if rows[0].MajorDerivSpot == nil || *rows[0].MajorDerivSpot <= 0 {
		t.Errorf("snapshot MajorDerivSpot = %v, want > 0", rows[0].MajorDerivSpot)
	}

	// 3. Re-run on the same day is a no-op (no upstream calls, still 1 row).
	callsBefore := up.marketCalls.Load()
	snap.syncOnce(context.Background())
	callsAfter := up.marketCalls.Load()
	if callsAfter != callsBefore {
		t.Errorf("upstream calls on re-run = %d, want %d (no-op)", callsAfter, callsBefore)
	}
	rows, err = store.loadBtcMarketDaily(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Errorf("rows after re-run = %d, want 1", len(rows))
	}
}

func TestBtcMarketsCFTCCDEFallbackIncludedInTotalOI(t *testing.T) {
	up := startMarketsTestUpstream(t)
	// Make direct Coinbase fail so CDE OI comes from the CFTC weekly fallback.
	up.coinbaseStatus.Store(http.StatusInternalServerError)
	up.binanceStatus.Store(http.StatusInternalServerError)
	up.okxStatus.Store(http.StatusInternalServerError)
	up.krakenStatus.Store(http.StatusInternalServerError)
	up.deribitStatus.Store(http.StatusInternalServerError)
	up.cgStatus.Store(http.StatusInternalServerError)

	h := newTestBitcoinHandler(t)
	h.btc.now = func() time.Time { return time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC) }

	rec := httptest.NewRecorder()
	h.BitcoinMarkets(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var data BtcMarketsData
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// Active venues with OI: Hyperliquid (41,064.00828 BTC * 81,484 = $3,346,060,650.69)
	// and CME ((20,752*5 + 28,400*0.10) = 106,600 BTC * 81,484 = $8,686,194,400.00).
	// CFTC CDE fallback: 173,743 * 0.01 = 1,737.43 BTC * 81,484 = $141,572,746.12.
	// Hand-calculated totalOIUSD = (41064.00828 + 106600.0 + 1737.43) * 81484.0 = $12,173,827,796.81.
	// Hand-calculated USRegulatedSharePct = (106600.0 + 1737.43) / (41064.00828 + 106600.0 + 1737.43) * 100 = 72.514286%.
	wantTotalOI := (41064.00828 + 106600.0 + 1737.43) * 81484.0
	wantUSRegPct := ((106600.0 + 1737.43) / (41064.00828 + 106600.0 + 1737.43)) * 100.0
	if data.TotalOIUSD == nil || math.Abs(*data.TotalOIUSD-wantTotalOI) > 1.0 {
		var got float64
		if data.TotalOIUSD != nil {
			got = *data.TotalOIUSD
		}
		t.Fatalf("TotalOIUSD with CFTC CDE fallback = %.2f, want %.2f", got, wantTotalOI)
	}
	if data.USRegulatedSharePct == nil || math.Abs(*data.USRegulatedSharePct-wantUSRegPct) > 1e-4 {
		var got float64
		if data.USRegulatedSharePct != nil {
			got = *data.USRegulatedSharePct
		}
		t.Fatalf("USRegulatedSharePct = %.6f, want %.6f", got, wantUSRegPct)
	}
}

func TestBtcMarketsFundingWeightedByPerpOIOnly(t *testing.T) {
	now := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.Contains(p, "/derivatives/api/v3/tickers"):
			// Kraken: PF_XBTUSD perp OI = 1,000 BTC ($100M at $100k), relativeFundingRate = 0.0001 (87.6% APR),
			// plus a huge dated future FF_XBTUSD_261225 with OI = 9,000 BTC ($900M).
			_, _ = w.Write([]byte(`{"result":"success","tickers":[
				{"symbol":"PF_XBTUSD","markPrice":100000,"indexPrice":100000,"vol24h":100,"openInterest":1000,"relativeFundingRate":0.0001,"suspended":false},
				{"symbol":"FF_XBTUSD_261225","markPrice":102000,"indexPrice":100000,"vol24h":100,"openInterest":9000,"maturityTime":"2026-12-25T16:00:00Z","suspended":false}
			]}`))
		case strings.HasPrefix(p, "/public/ticker"):
			// Deribit: BTC-PERPETUAL perp OI = $300M, funding_8h = 0.0002 (21.9% APR).
			_, _ = w.Write([]byte(`{"result":{"instrument_name":"BTC-PERPETUAL","mark_price":100000,"index_price":100000,"open_interest":300000000,"funding_8h":0.0002,"stats":{"volume_usd":50000000}}}`))
		case strings.HasPrefix(p, "/public/get_book_summary_by_currency"):
			// Deribit dated future BTC-25DEC26 has $100M OI (should NOT dilute BTC-PERPETUAL funding weight).
			_, _ = w.Write([]byte(`{"result":[{"instrument_name":"BTC-25DEC26","mark_price":102000,"estimated_delivery_price":100000,"open_interest":100000000,"volume_usd":10000000}]}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	stubAllBtcUpstreams(t, srv.URL)
	btcKrakenFuturesTickURL = srv.URL + "/derivatives/api/v3/tickers"
	btcDeribitBaseURL = srv.URL

	h := newTestBitcoinHandler(t)
	h.btc.now = func() time.Time { return now }

	rec := httptest.NewRecorder()
	h.BitcoinMarkets(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil))
	var data BtcMarketsData
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// Perp weights only: Kraken PF = $100M at 87.6% APR, Deribit PERP = $300M at 21.9% APR.
	// Weighted APR = (100M * 87.6 + 300M * 21.9) / 400M = 38.325% APR.
	// (If total venue OI were used: Kraken $1,018M vs Deribit $400M -> 69.067% APR.)
	wantAPR := (100e6*fundingAPR(0.0001, 1.0) + 300e6*fundingAPR(0.0002, 8.0)) / 400e6
	if data.FundingOIWeightedAPR == nil || math.Abs(*data.FundingOIWeightedAPR-wantAPR) > 1e-4 {
		var got float64
		if data.FundingOIWeightedAPR != nil {
			got = *data.FundingOIWeightedAPR
		}
		t.Fatalf("FundingOIWeightedAPR = %.4f, want %.4f (weighted by perp OI only)", got, wantAPR)
	}
}

func TestBtcBasisExcludesNearExpiryUnderTwoDays(t *testing.T) {
	now := time.Date(2026, 10, 17, 8, 48, 0, 0, time.UTC) // 0.3 days before 2026-10-17T16:00:00Z
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.Contains(p, "/derivatives/api/v3/tickers"):
			_, _ = w.Write([]byte(`{"result":"success","tickers":[
				{"symbol":"PF_XBTUSD","markPrice":100000,"indexPrice":100000,"vol24h":100,"openInterest":1000,"relativeFundingRate":0.0001,"suspended":false},
				{"symbol":"FF_XBTUSD_261017","markPrice":100500,"indexPrice":100000,"vol24h":50,"openInterest":200,"maturityTime":"2026-10-17T16:00:00Z","suspended":false},
				{"symbol":"FF_XBTUSD_261127","markPrice":101000,"indexPrice":100000,"vol24h":80,"openInterest":500,"maturityTime":"2026-11-27T16:00:00Z","suspended":false}
			]}`))
		case strings.HasPrefix(p, "/public/ticker"):
			_, _ = w.Write([]byte(`{"result":{"instrument_name":"BTC-PERPETUAL","mark_price":100000,"index_price":100000,"open_interest":100000000,"funding_8h":0.0001,"stats":{"volume_usd":10000000}}}`))
		case strings.HasPrefix(p, "/public/get_book_summary_by_currency"):
			// BTC-18OCT26 settles at 2026-10-18T08:00:00Z (< 1 day away); BTC-25DEC26 settles > 60 days away.
			_, _ = w.Write([]byte(`{"result":[
				{"instrument_name":"BTC-18OCT26","mark_price":100500,"estimated_delivery_price":100000,"open_interest":10000000,"volume_usd":1000000},
				{"instrument_name":"BTC-25DEC26","mark_price":102000,"estimated_delivery_price":100000,"open_interest":50000000,"volume_usd":5000000}
			]}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	stubAllBtcUpstreams(t, srv.URL)
	btcKrakenFuturesTickURL = srv.URL + "/derivatives/api/v3/tickers"
	btcDeribitBaseURL = srv.URL

	kr := newKrakenAdapter(func() time.Time { return now })
	krOut, krCode := kr.Fetch(context.Background())
	if krCode != "" {
		t.Fatalf("kraken fetch code = %q", krCode)
	}
	for _, bp := range krOut.BasisPoints {
		if bp.DaysToExpiry < 2.0 {
			t.Fatalf("kraken BasisPoints contains near-expiry contract %s with DaysToExpiry=%.2f (< 2.0)", bp.Instrument, bp.DaysToExpiry)
		}
	}
	if len(krOut.BasisPoints) != 1 || krOut.BasisPoints[0].Instrument != "FF_XBTUSD_261127" {
		t.Fatalf("kraken BasisPoints = %+v, want only FF_XBTUSD_261127", krOut.BasisPoints)
	}

	db := newDeribitAdapter(func() time.Time { return now })
	dbOut, dbCode := db.Fetch(context.Background())
	if dbCode != "" {
		t.Fatalf("deribit fetch code = %q", dbCode)
	}
	for _, bp := range dbOut.BasisPoints {
		if bp.DaysToExpiry < 2.0 {
			t.Fatalf("deribit BasisPoints contains near-expiry contract %s with DaysToExpiry=%.2f (< 2.0)", bp.Instrument, bp.DaysToExpiry)
		}
	}
	if len(dbOut.BasisPoints) != 1 || dbOut.BasisPoints[0].Instrument != "BTC-25DEC26" {
		t.Fatalf("deribit BasisPoints = %+v, want only BTC-25DEC26", dbOut.BasisPoints)
	}
}

func TestMarketsDeribitDVOLAndVRP(t *testing.T) {
	_ = startMarketsTestUpstream(t)
	h := newTestBitcoinHandler(t)
	now := time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC)
	h.btc.now = func() time.Time { return now }

	// Seed 40 days of BTC prices so 30d realized volatility (RV30) is populated.
	priceSeed := []btcPriceDay{{Day: "2010-08-18", Close: 0.07, Source: "blockchain_com"}}
	for i := 40; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		closePx := 75_000.0 + float64(40-i)*150.0
		if i%2 == 0 {
			closePx += 400.0
		}
		priceSeed = append(priceSeed, btcPriceDay{
			Day:    d,
			Close:  closePx,
			Source: "coinbase",
		})
	}
	h.btc.prices.now = func() time.Time { return now }
	h.btc.prices.putRows(context.Background(), priceSeed)
	h.btc.prices.lastSync = time.Now()

	rec := httptest.NewRecorder()
	h.BitcoinMarkets(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var data BtcMarketsData
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(data.DVOL) != 3 {
		t.Fatalf("len(DVOL) = %d, want 3 candles from Deribit DVOL", len(data.DVOL))
	}
	if data.DVOLLatest == nil || math.Abs(*data.DVOLLatest-53.6) > 1e-6 {
		t.Fatalf("DVOLLatest = %v, want 53.6", data.DVOLLatest)
	}
	if data.RV30 == nil {
		t.Fatalf("RV30 = nil, want > 0")
	}
	wantVRP := *data.DVOLLatest - *data.RV30
	if data.VRP == nil || math.Abs(*data.VRP-wantVRP) > 1e-6 {
		t.Fatalf("VRP = %v, want %f (DVOL - RV30)", data.VRP, wantVRP)
	}

	// Daily snapshotter must also persist DVOL and VRP into btc_market_daily.
	store := newTestRiskStore(t)
	h.btc.store = store
	snap := newBtcMarketSnapshotter(h, store, func() time.Time { return now })
	snap.syncOnce(context.Background())
	rows, err := store.loadBtcMarketDaily(context.Background(), 30)
	if err != nil {
		t.Fatalf("loadBtcMarketDaily: %v", err)
	}
	if len(rows) != 1 || rows[0].DVOL == nil || math.Abs(*rows[0].DVOL-53.6) > 1e-6 || rows[0].VRP == nil {
		t.Fatalf("btc_market_daily row = %+v, want DVOL=53.6 and non-nil VRP", rows)
	}
}

func TestCFTCBitcoinLiveSocrataPositionFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"market_and_exchange_names": "BITCOIN - CHICAGO MERCANTILE EXCHANGE",
				"cftc_contract_market_code": "133741",
				"report_date_as_yyyy_mm_dd": "2026-11-17T00:00:00.000",
				"contract_units": "(5 Bitcoins)",
				"open_interest_all": "19257",
				"dealer_positions_long_all": "5008",
				"dealer_positions_short_all": "5511",
				"asset_mgr_positions_long": "3901",
				"asset_mgr_positions_short": "1616",
				"lev_money_positions_long": "6264",
				"lev_money_positions_short": "7475",
				"other_rept_positions_long": "98",
				"other_rept_positions_short": "575"
			}
		]`))
	}))
	defer srv.Close()
	orig := btcCFTCTFFBaseURL
	btcCFTCTFFBaseURL = srv.URL
	defer func() { btcCFTCTFFBaseURL = orig }()

	got, code := fetchCFTCBitcoin(context.Background(), 52)
	if code != "" || got == nil || len(got.CMEHistory) != 1 {
		t.Fatalf("fetchCFTCBitcoin failed: code=%q got=%+v", code, got)
	}
	pt := got.CMEHistory[0]
	if pt.AssetManagersNetBTC != 11425 {
		t.Fatalf("AssetManagersNetBTC = %v, want 11425", pt.AssetManagersNetBTC)
	}
	if pt.LeveragedFundsNetBTC != -6055 {
		t.Fatalf("LeveragedFundsNetBTC = %v, want -6055", pt.LeveragedFundsNetBTC)
	}
	if pt.DealersNetBTC != -2515 {
		t.Fatalf("DealersNetBTC = %v, want -2515", pt.DealersNetBTC)
	}
	if pt.OtherReportablesNetBTC != -2385 {
		t.Fatalf("OtherReportablesNetBTC = %v, want -2385", pt.OtherReportablesNetBTC)
	}
}

func TestCFTCBitcoinRejectsEmptyPositionFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"market_and_exchange_names": "BITCOIN - CHICAGO MERCANTILE EXCHANGE",
				"cftc_contract_market_code": "133741",
				"report_date_as_yyyy_mm_dd": "2026-11-17T00:00:00.000",
				"contract_units": "(5 Bitcoins)",
				"open_interest_all": "19257",
				"dealer_positions_long_all": "5008",
				"dealer_positions_short_all": "5511"
			}
		]`))
	}))
	defer srv.Close()
	orig := btcCFTCTFFBaseURL
	btcCFTCTFFBaseURL = srv.URL
	defer func() { btcCFTCTFFBaseURL = orig }()

	got, code := fetchCFTCBitcoin(context.Background(), 52)
	if code != "bad_response" || got != nil {
		t.Fatalf("expected bad_response on missing position fields, got code=%q got=%+v", code, got)
	}
}

func TestBtcMarketDailySnapshotSyncsUntouchedPricesBeforeCapture(t *testing.T) {
	_ = startMarketsTestUpstream(t)
	store := openTestRiskStore(t)

	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
		var candles [][]float64
		for i := 0; i <= 34; i++ {
			d := base.AddDate(0, 0, i)
			px := 75000.0 + float64(i)*120.0
			if i%2 == 0 {
				px += 500.0
			}
			candles = append(candles, []float64{float64(d.Unix()), px - 100, px + 100, px, px, 1000})
		}
		_ = json.NewEncoder(w).Encode(candles)
	}))
	defer cbSrv.Close()

	now := time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC)
	h := newTestBitcoinHandler(t)
	h.btc.store = store
	h.btc.now = func() time.Time { return now }
	_ = store.upsertBtcPrices(context.Background(), []btcPriceDay{
		{Day: "2010-08-18", Close: 0.07, Source: "blockchain_com"},
		{Day: "2026-09-11", Close: 74900, Source: "coinbase"},
	}, now)
	settings := BitcoinConfig{}.settings()
	settings.Providers["blockchain_com"] = false
	settings.Providers["coinmetrics"] = false
	settings.Providers["kraken"] = false
	ps := newBtcPriceSyncer(store, settings, func() time.Time { return now })
	ps.coinbaseCandlesURL = cbSrv.URL
	h.btc.prices = ps

	snap := newBtcMarketSnapshotter(h, store, func() time.Time { return now })
	snap.syncOnce(context.Background())

	rows, err := store.loadBtcMarketDaily(context.Background(), 30)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	if rows[0].RV30 == nil || *rows[0].RV30 <= 0 {
		t.Fatalf("expected fresh non-nil RV30 after untouched-restart snapshot, got %+v", rows[0])
	}
	if rows[0].VRP == nil {
		t.Fatalf("expected non-nil VRP, got %+v", rows[0])
	}
	if cov := ps.priceCoverage(); cov.Latest != "2026-10-16" {
		t.Fatalf("price coverage latest = %q, want 2026-10-16", cov.Latest)
	}
}

func TestMarketsCFTCCDEFallbackUpdatesCoinbaseRowWithoutDuplicateOIShare(t *testing.T) {
	up := startMarketsTestUpstream(t)
	up.coinbaseStatus.Store(http.StatusInternalServerError)

	h := newTestBitcoinHandler(t)
	h.btc.now = func() time.Time { return time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC) }

	rec := httptest.NewRecorder()
	h.BitcoinMarkets(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/bitcoin/markets", nil))
	var data BtcMarketsData
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	var cbRows int
	var cbVenue *BtcVenueRow
	for i := range data.Venues {
		if data.Venues[i].Venue == "coinbase" {
			cbVenue = &data.Venues[i]
		}
	}
	for _, sh := range data.OIShares {
		if sh.Venue == "coinbase" {
			cbRows++
		}
	}
	if cbVenue == nil || cbVenue.OIUSD == nil || *cbVenue.OIUSD <= 0 {
		t.Fatalf("expected CFTC CDE fallback to populate venues[coinbase].OIUSD, got %+v", cbVenue)
	}
	if cbRows != 1 {
		t.Fatalf("oi_shares coinbase entries = %d, want 1", cbRows)
	}
	if len(cbVenue.Sources) == 0 || cbVenue.Sources[0].Via != "cftc" || cbVenue.Sources[0].Status != "ok" || cbVenue.Sources[0].Error != "" {
		t.Fatalf("venues[coinbase].Sources[0] = %+v, want via=cftc status=ok error=''", cbVenue.Sources)
	}
	var topCB *SourceStatus
	for i := range data.Sources {
		if data.Sources[i].ID == "coinbase" {
			topCB = &data.Sources[i]
			break
		}
	}
	if topCB == nil || topCB.Via != "cftc" || topCB.Status != "ok" || topCB.Error != "" {
		t.Fatalf("top-level Sources[coinbase] = %+v, want via=cftc status=ok error=''", topCB)
	}
}

func TestCFTCBitcoinRejectsSchemaDriftOnLatestWeek(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"market_and_exchange_names": "BITCOIN - CHICAGO MERCANTILE EXCHANGE",
				"cftc_contract_market_code": "133741",
				"report_date_as_yyyy_mm_dd": "2026-11-24T00:00:00.000",
				"contract_units": "(5 Bitcoins)",
				"open_interest_all": "20000",
				"dealer_positions_long_all": "5000",
				"dealer_positions_short_all": "5000"
			},
			{
				"market_and_exchange_names": "BITCOIN - CHICAGO MERCANTILE EXCHANGE",
				"cftc_contract_market_code": "133741",
				"report_date_as_yyyy_mm_dd": "2026-11-17T00:00:00.000",
				"contract_units": "(5 Bitcoins)",
				"open_interest_all": "19257",
				"dealer_positions_long_all": "5008",
				"dealer_positions_short_all": "5511",
				"asset_mgr_positions_long": "3901",
				"asset_mgr_positions_short": "1616",
				"lev_money_positions_long": "6264",
				"lev_money_positions_short": "7475",
				"other_rept_positions_long": "98",
				"other_rept_positions_short": "575"
			}
		]`))
	}))
	defer srv.Close()
	orig := btcCFTCTFFBaseURL
	btcCFTCTFFBaseURL = srv.URL
	defer func() { btcCFTCTFFBaseURL = orig }()

	got, code := fetchCFTCBitcoin(context.Background(), 52)
	if code != "bad_response" || got != nil {
		t.Fatalf("expected bad_response when newest week has schema drift, got code=%q got=%+v", code, got)
	}
}

func TestPutBtcMarketDailyMonotonicPreservesNonNullFields(t *testing.T) {
	ctx := context.Background()
	store := openTestRiskStore(t)
	now := time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC)

	// 1. Initial insert with valid total_oi_usd and null rv30.
	inserted, err := store.putBtcMarketDaily(ctx, BtcMarketDailyPoint{
		Date:       "2026-10-17",
		TotalOIUSD: btcFloatPtr(40e9),
		DVOL:       btcFloatPtr(52.0),
	}, now)
	if err != nil || !inserted {
		t.Fatalf("initial insert: inserted=%v err=%v", inserted, err)
	}

	// 2. Degraded retry (total_oi_usd=nil, rv30=55) must NOT wipe existing total_oi_usd.
	updated, err := store.putBtcMarketDaily(ctx, BtcMarketDailyPoint{
		Date: "2026-10-17",
		RV30: btcFloatPtr(55.0),
	}, now.Add(time.Hour))
	if err != nil || updated {
		t.Fatalf("degraded retry updated=%v err=%v, want false", updated, err)
	}

	// 3. No-op retry (still rv30=nil) must NOT rewrite row.
	updated, err = store.putBtcMarketDaily(ctx, BtcMarketDailyPoint{
		Date:       "2026-10-17",
		TotalOIUSD: btcFloatPtr(39e9),
	}, now.Add(2*time.Hour))
	if err != nil || updated {
		t.Fatalf("no-improvement retry updated=%v err=%v, want false", updated, err)
	}

	// 4. Complete retry (both total_oi_usd and rv30 non-null) MUST update.
	updated, err = store.putBtcMarketDaily(ctx, BtcMarketDailyPoint{
		Date:       "2026-10-17",
		TotalOIUSD: btcFloatPtr(41e9),
		RV30:       btcFloatPtr(55.0),
	}, now.Add(3*time.Hour))
	if err != nil || !updated {
		t.Fatalf("complete retry updated=%v err=%v, want true", updated, err)
	}

	// 5. Subsequent retry with rv30=nil must NOT regress the complete row.
	updated, err = store.putBtcMarketDaily(ctx, BtcMarketDailyPoint{
		Date:       "2026-10-17",
		TotalOIUSD: btcFloatPtr(42e9),
	}, now.Add(4*time.Hour))
	if err != nil || updated {
		t.Fatalf("regressive retry updated=%v err=%v, want false", updated, err)
	}

	rows, err := store.loadBtcMarketDaily(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	if rows[0].TotalOIUSD == nil || *rows[0].TotalOIUSD != 41e9 || rows[0].RV30 == nil || *rows[0].RV30 != 55.0 {
		t.Fatalf("final stored row = %+v, want TotalOIUSD=41e9 RV30=55.0", rows[0])
	}
}
