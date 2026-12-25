package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	btcBinanceFapiBaseURL   = "https://fapi.binance.com"
	btcBinanceDapiBaseURL   = "https://dapi.binance.com"
	btcOKXBaseURL             = "https://www.okx.com"
	btcCoinbaseCDEProductsURL = "https://api.coinbase.com/api/v3/brokerage/market/products?product_type=FUTURE"
	btcKrakenFuturesTickURL   = "https://futures.kraken.com/derivatives/api/v3/tickers"
	btcHyperliquidInfoURL   = "https://api.hyperliquid.xyz/info"
	btcDeribitBaseURL       = "https://www.deribit.com/api/v2"
)

const (
	btcBinanceGeoBlockTTL   = 24 * time.Hour
	btcBinanceGeoBlockedKey = "binance_geo_blocked_until"
	btcBinanceCoinMSizeUSD  = 100.0
	btcDefaultCDESizeBTC    = 0.01
	btcMinBasisDaysToExpiry = 2.0
)

// BtcVenueRow is one line of the Markets venue board. Amounts in USD notional unless noted.
type BtcVenueRow struct {
	Venue         string         `json:"venue"` // binance | okx | coinbase | kraken | hyperliquid | deribit | bybit | cme
	Kind          string         `json:"kind"`  // cex_offshore | cex_us | dex | regulated_futures
	Spot24hUSD    *float64       `json:"spot_24h_usd"`
	Depth2pctUSD  *float64       `json:"depth_2pct_usd"` // (+2 % ask side + −2 % bid side) / 2
	SpreadPct     *float64       `json:"spread_pct"`
	Deriv24hUSD   *float64       `json:"deriv_24h_usd"`
	OIUSD         *float64       `json:"oi_usd"`
	OIBTC         *float64       `json:"oi_btc"`
	Funding8hPct  *float64       `json:"funding_8h_pct"`
	FundingAPRPct *float64       `json:"funding_apr_pct"`
	PremiumPct    *float64       `json:"premium_pct"`
	Weekly        bool           `json:"weekly,omitempty"` // CME (CFTC)
	Sources       []SourceStatus `json:"sources"`
}

// BtcBasisPoint represents one dated futures contract on the annualized basis curve.
type BtcBasisPoint struct {
	Venue        string  `json:"venue"`
	Instrument   string  `json:"instrument"`
	Expiry       string  `json:"expiry"`
	DaysToExpiry float64 `json:"days_to_expiry"`
	FuturePrice  float64 `json:"future_price"`
	SpotIndex    float64 `json:"spot_index"`
	BasisAPRPct  float64 `json:"basis_apr_pct"`
	OIUSD        float64 `json:"oi_usd"`
	Volume24hUSD float64 `json:"volume_24h_usd"`
}

// BtcDVOLPoint is one daily Deribit volatility index (DVOL) candle.
type BtcDVOLPoint struct {
	Date  string  `json:"date"`
	Open  float64 `json:"open"`
	High  float64 `json:"high"`
	Low   float64 `json:"low"`
	Close float64 `json:"close"`
}

// BtcOKXRubikPoint is one daily point from OKX's 180-day contract OI/volume series.
type BtcOKXRubikPoint struct {
	Date         string  `json:"date"`
	OIUSD        float64 `json:"oi_usd"`
	Volume24hUSD float64 `json:"volume_24h_usd"`
}

// btcVenueDeriv holds normalized derivatives telemetry for a single venue.
type btcVenueDeriv struct {
	Venue         string
	Kind          string
	MarkPrice     float64
	IndexPrice    float64
	Deriv24hUSD   *float64
	OIUSD         *float64
	OIBTC         *float64
	PerpOIUSD     *float64
	Funding8hPct  *float64
	FundingAPRPct *float64
	PremiumPct    *float64
	IntervalHours float64

	// Sub-venue breakdown fields for verification and US-regulated share calculation.
	USDMVol24hUSD      *float64
	USDMOIUSD          *float64
	USDMOIBTC          *float64
	CoinMVol24hUSD     *float64
	CoinMOIUSD         *float64
	CoinMOIBTC         *float64
	INTXNotional24hUSD *float64
	INTXOIBTC          *float64
	INTXOIUSD          *float64
	CDEVol24hUSD       *float64
	CDEOIBTC           *float64
	CDEOIUSD           *float64

	BasisPoints    []BtcBasisPoint
	PartialWarning string
}

func (d btcVenueDeriv) toVenueRow(sources []SourceStatus) BtcVenueRow {
	return BtcVenueRow{
		Venue:         d.Venue,
		Kind:          d.Kind,
		Deriv24hUSD:   d.Deriv24hUSD,
		OIUSD:         d.OIUSD,
		OIBTC:         d.OIBTC,
		Funding8hPct:  d.Funding8hPct,
		FundingAPRPct: d.FundingAPRPct,
		PremiumPct:    d.PremiumPct,
		Sources:       sources,
	}
}

type btcVenueAdapter interface {
	ID() string
	Fetch(ctx context.Context) (btcVenueDeriv, string)
}

func btcFloatPtr(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	x := v
	return &x
}

func parseBtcFloat(s string) (float64, bool) {
	return parseFiniteFloat(s)
}

// -----------------------------------------------------------------------------
// 1. Binance adapter (USD-M + COIN-M, auto geo_blocked 24h memory + SQLite)
// -----------------------------------------------------------------------------

type binanceAdapter struct {
	fapiBaseURL string
	dapiBaseURL string
	store       *riskStore
	now         func() time.Time

	mu              sync.Mutex
	geoBlockedUntil time.Time
}

func newBinanceAdapter(store *riskStore, now func() time.Time) *binanceAdapter {
	if now == nil {
		now = time.Now
	}
	return &binanceAdapter{
		store: store,
		now:   now,
	}
}

func (a *binanceAdapter) setDeps(store *riskStore, now func() time.Time) {
	a.mu.Lock()
	if store != nil {
		a.store = store
	}
	if now != nil {
		a.now = now
	}
	a.mu.Unlock()
}

func (a *binanceAdapter) getDeps() (*riskStore, func() time.Time) {
	a.mu.Lock()
	st := a.store
	nw := a.now
	a.mu.Unlock()
	if nw == nil {
		nw = time.Now
	}
	return st, nw
}

func (a *binanceAdapter) ID() string { return "binance" }

func (a *binanceAdapter) isGeoBlocked(ctx context.Context, now time.Time) bool {
	a.mu.Lock()
	until := a.geoBlockedUntil
	st := a.store
	a.mu.Unlock()
	if now.Before(until) {
		return true
	}
	if st != nil {
		if raw, ok, err := st.getBtcKV(ctx, btcBinanceGeoBlockedKey); err == nil && ok && raw != "" {
			if t, pErr := time.Parse(time.RFC3339, raw); pErr == nil && now.Before(t) {
				a.mu.Lock()
				a.geoBlockedUntil = t
				a.mu.Unlock()
				return true
			}
		}
	}
	return false
}

func (a *binanceAdapter) markGeoBlocked(ctx context.Context, now time.Time) {
	until := now.UTC().Add(btcBinanceGeoBlockTTL)
	a.mu.Lock()
	a.geoBlockedUntil = until
	st := a.store
	a.mu.Unlock()
	if st != nil {
		_ = st.setBtcKV(ctx, btcBinanceGeoBlockedKey, until.Format(time.RFC3339))
	}
}

func (a *binanceAdapter) Fetch(ctx context.Context) (btcVenueDeriv, string) {
	_, nowFn := a.getDeps()
	now := nowFn().UTC()
	out := btcVenueDeriv{Venue: "binance", Kind: "cex_offshore", IntervalHours: 8}
	if a.isGeoBlocked(ctx, now) {
		return out, "geo_blocked"
	}

	fapi := strings.TrimRight(a.fapiBaseURL, "/")
	dapi := strings.TrimRight(a.dapiBaseURL, "/")
	if fapi == "" {
		fapi = btcBinanceFapiBaseURL
	}
	if dapi == "" {
		dapi = btcBinanceDapiBaseURL
	}

	var fTicker struct {
		LastPrice   string `json:"lastPrice"`
		Volume      string `json:"volume"`
		QuoteVolume string `json:"quoteVolume"`
	}
	if code := btcGetJSON(ctx, fapi+"/fapi/v1/ticker/24hr?symbol=BTCUSDT", btcDefaultMaxBody, &fTicker); code != "" {
		if code == "geo_blocked" {
			a.markGeoBlocked(ctx, now)
		}
		return out, code
	}

	var fOI struct {
		OpenInterest string `json:"openInterest"`
	}
	var fPrem struct {
		MarkPrice       string `json:"markPrice"`
		IndexPrice      string `json:"indexPrice"`
		LastFundingRate string `json:"lastFundingRate"`
	}
	var uTicker struct {
		Symbol      string `json:"symbol"`
		LastPrice   string `json:"lastPrice"`
		QuoteVolume string `json:"quoteVolume"`
	}
	var uOI struct {
		Symbol       string `json:"symbol"`
		OpenInterest string `json:"openInterest"`
	}
	var uPrem struct {
		Symbol          string `json:"symbol"`
		MarkPrice       string `json:"markPrice"`
		LastFundingRate string `json:"lastFundingRate"`
	}
	var dTickers []struct {
		Volume string `json:"volume"`
	}
	var dOI struct {
		OpenInterest string `json:"openInterest"`
	}

	var (
		wg                                       sync.WaitGroup
		fOICode, fPremCode                       string
		uTkCode, uOICode, dTkCode, dOICode       string
	)
	wg.Go(func() { fOICode = btcGetJSON(ctx, fapi+"/fapi/v1/openInterest?symbol=BTCUSDT", btcDefaultMaxBody, &fOI) })
	wg.Go(func() { fPremCode = btcGetJSON(ctx, fapi+"/fapi/v1/premiumIndex?symbol=BTCUSDT", btcDefaultMaxBody, &fPrem) })
	wg.Go(func() { uTkCode = btcGetJSON(ctx, fapi+"/fapi/v1/ticker/24hr?symbol=BTCUSDC", btcDefaultMaxBody, &uTicker) })
	wg.Go(func() { uOICode = btcGetJSON(ctx, fapi+"/fapi/v1/openInterest?symbol=BTCUSDC", btcDefaultMaxBody, &uOI) })
	wg.Go(func() { _ = btcGetJSON(ctx, fapi+"/fapi/v1/premiumIndex?symbol=BTCUSDC", btcDefaultMaxBody, &uPrem) })
	wg.Go(func() { dTkCode = btcGetJSON(ctx, dapi+"/dapi/v1/ticker/24hr?symbol=BTCUSD_PERP", btcDefaultMaxBody, &dTickers) })
	wg.Go(func() { dOICode = btcGetJSON(ctx, dapi+"/dapi/v1/openInterest?symbol=BTCUSD_PERP", btcDefaultMaxBody, &dOI) })
	wg.Wait()

	if fOICode != "" {
		if fOICode == "geo_blocked" {
			a.markGeoBlocked(ctx, now)
		}
		return out, fOICode
	}
	if fPremCode != "" {
		if fPremCode == "geo_blocked" {
			a.markGeoBlocked(ctx, now)
		}
		return out, fPremCode
	}

	mark, _ := parseBtcFloat(fPrem.MarkPrice)
	if mark <= 0 {
		mark, _ = parseBtcFloat(fTicker.LastPrice)
	}
	idxPx, _ := parseBtcFloat(fPrem.IndexPrice)
	out.MarkPrice = mark
	out.IndexPrice = idxPx

	usdmVol, okVol := parseBtcFloat(fTicker.QuoteVolume)
	usdmOIBTC, okOI := parseBtcFloat(fOI.OpenInterest)
	if !okVol || !okOI || mark <= 0 {
		return out, "bad_response"
	}
	usdmOIUSD := usdmOIBTC * mark
	out.USDMVol24hUSD = btcFloatPtr(usdmVol)
	out.USDMOIBTC = btcFloatPtr(usdmOIBTC)
	out.USDMOIUSD = btcFloatPtr(usdmOIUSD)
	out.PerpOIUSD = btcFloatPtr(usdmOIUSD)

	if rate, ok := parseBtcFloat(fPrem.LastFundingRate); ok {
		out.Funding8hPct = btcFloatPtr(rate * 100.0)
		out.FundingAPRPct = btcFloatPtr(fundingAPR(rate, 8.0))
	}
	if idxPx > 0 && mark > 0 {
		out.PremiumPct = btcFloatPtr((mark/idxPx - 1.0) * 100.0)
	}

	totalVolUSD := usdmVol
	totalOIUSD := usdmOIUSD
	totalOIBTC := usdmOIBTC

	// Best-effort USD-M BTCUSDC perpetual (symbol-checked to avoid double-counting path-only mocks).
	if uTkCode == "" &&
		strings.EqualFold(uTicker.Symbol, "BTCUSDC") &&
		uOICode == "" &&
		strings.EqualFold(uOI.Symbol, "BTCUSDC") {
		uMark, _ := parseBtcFloat(uPrem.MarkPrice)
		if uMark <= 0 {
			uMark, _ = parseBtcFloat(uTicker.LastPrice)
		}
		if uMark <= 0 {
			uMark = mark
		}
		if uv, ok := parseBtcFloat(uTicker.QuoteVolume); ok && uv > 0 {
			totalVolUSD += uv
			out.USDMVol24hUSD = btcFloatPtr(*out.USDMVol24hUSD + uv)
		}
		if uoiBTC, ok := parseBtcFloat(uOI.OpenInterest); ok && uoiBTC > 0 && uMark > 0 {
			uoiUSD := uoiBTC * uMark
			totalOIBTC += uoiBTC
			totalOIUSD += uoiUSD
			out.USDMOIBTC = btcFloatPtr(*out.USDMOIBTC + uoiBTC)
			out.USDMOIUSD = btcFloatPtr(*out.USDMOIUSD + uoiUSD)
			if strings.EqualFold(uPrem.Symbol, "BTCUSDC") {
				if uRate, okR := parseBtcFloat(uPrem.LastFundingRate); okR && out.FundingAPRPct != nil && out.PerpOIUSD != nil {
					prevOI := *out.PerpOIUSD
					newOI := prevOI + uoiUSD
					out.FundingAPRPct = btcFloatPtr((*out.FundingAPRPct*prevOI + fundingAPR(uRate, 8.0)*uoiUSD) / newOI)
					out.Funding8hPct = btcFloatPtr((*out.Funding8hPct*prevOI + (uRate*100.0)*uoiUSD) / newOI)
					out.PerpOIUSD = btcFloatPtr(newOI)
				}
			}
		}
	}

	// COIN-M BTCUSD_PERP ($100 contract size)
	if dTkCode == "" && len(dTickers) > 0 {
		if contracts, ok := parseBtcFloat(dTickers[0].Volume); ok && contracts >= 0 {
			cVolUSD := contracts * btcBinanceCoinMSizeUSD
			out.CoinMVol24hUSD = btcFloatPtr(cVolUSD)
			totalVolUSD += cVolUSD
		}
	} else if dTkCode == "geo_blocked" {
		a.markGeoBlocked(ctx, now)
		return out, "geo_blocked"
	} else if dTkCode != "" && out.PartialWarning == "" {
		out.PartialWarning = "coinm_" + dTkCode
	}

	if dOICode == "" {
		if contracts, ok := parseBtcFloat(dOI.OpenInterest); ok && contracts >= 0 {
			cOIUSD := contracts * btcBinanceCoinMSizeUSD
			cOIBTC := cOIUSD / mark
			out.CoinMOIUSD = btcFloatPtr(cOIUSD)
			out.CoinMOIBTC = btcFloatPtr(cOIBTC)
			totalOIUSD += cOIUSD
			totalOIBTC += cOIBTC
		}
	} else if dOICode == "geo_blocked" {
		a.markGeoBlocked(ctx, now)
		return out, "geo_blocked"
	} else if dOICode != "" && out.PartialWarning == "" {
		out.PartialWarning = "coinm_" + dOICode
	}

	out.Deriv24hUSD = btcFloatPtr(totalVolUSD)
	out.OIUSD = btcFloatPtr(totalOIUSD)
	out.OIBTC = btcFloatPtr(totalOIBTC)
	return out, ""
}

// -----------------------------------------------------------------------------
// 2. OKX adapter (BTC-USDT-SWAP ticker, open-interest, funding-rate, rubik)
// -----------------------------------------------------------------------------

type okxAdapter struct {
	baseURL string
}

func newOKXAdapter() *okxAdapter {
	return &okxAdapter{baseURL: btcOKXBaseURL}
}

func okxEnvelopeErrCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" || code == "0" {
		return ""
	}
	if code == "50011" {
		return "rate_limited"
	}
	return "bad_response"
}

func (a *okxAdapter) ID() string { return "okx" }

func (a *okxAdapter) Fetch(ctx context.Context) (btcVenueDeriv, string) {
	out := btcVenueDeriv{Venue: "okx", Kind: "cex_offshore", IntervalHours: 8}
	base := strings.TrimRight(a.baseURL, "/")
	if base == "" {
		base = btcOKXBaseURL
	}

	var tickerResp struct {
		Code string `json:"code"`
		Data []struct {
			Last      string `json:"last"`
			VolCcy24h string `json:"volCcy24h"`
		} `json:"data"`
	}
	var oiResp struct {
		Code string `json:"code"`
		Data []struct {
			OICcy string `json:"oiCcy"`
			OIUsd string `json:"oiUsd"`
		} `json:"data"`
	}
	var fundResp struct {
		Code string `json:"code"`
		Data []struct {
			FundingRate     string `json:"fundingRate"`
			FundingTime     string `json:"fundingTime"`
			NextFundingTime string `json:"nextFundingTime"`
			Premium         string `json:"premium"`
		} `json:"data"`
	}
	var invTk struct {
		Code string `json:"code"`
		Data []struct {
			InstID    string `json:"instId"`
			Last      string `json:"last"`
			VolCcy24h string `json:"volCcy24h"`
		} `json:"data"`
	}
	var invOI struct {
		Code string `json:"code"`
		Data []struct {
			InstID string `json:"instId"`
			OICcy  string `json:"oiCcy"`
			OIUsd  string `json:"oiUsd"`
		} `json:"data"`
	}
	var invFund struct {
		Code string `json:"code"`
		Data []struct {
			InstID          string `json:"instId"`
			FundingRate     string `json:"fundingRate"`
			FundingTime     string `json:"fundingTime"`
			NextFundingTime string `json:"nextFundingTime"`
		} `json:"data"`
	}

	var (
		wg                                                 sync.WaitGroup
		tkCode, oiCode, fundCode                           string
		invTkCode, invOICode, invFundCode                  string
	)
	wg.Go(func() { tkCode = btcGetJSON(ctx, base+"/api/v5/market/ticker?instId=BTC-USDT-SWAP", btcDefaultMaxBody, &tickerResp) })
	wg.Go(func() { oiCode = btcGetJSON(ctx, base+"/api/v5/public/open-interest?instType=SWAP&instId=BTC-USDT-SWAP", btcDefaultMaxBody, &oiResp) })
	wg.Go(func() { fundCode = btcGetJSON(ctx, base+"/api/v5/public/funding-rate?instId=BTC-USDT-SWAP", btcDefaultMaxBody, &fundResp) })
	wg.Go(func() { invTkCode = btcGetJSON(ctx, base+"/api/v5/market/ticker?instId=BTC-USD-SWAP", btcDefaultMaxBody, &invTk) })
	wg.Go(func() { invOICode = btcGetJSON(ctx, base+"/api/v5/public/open-interest?instType=SWAP&instId=BTC-USD-SWAP", btcDefaultMaxBody, &invOI) })
	wg.Go(func() { invFundCode = btcGetJSON(ctx, base+"/api/v5/public/funding-rate?instId=BTC-USD-SWAP", btcDefaultMaxBody, &invFund) })
	wg.Wait()

	if tkCode != "" {
		return out, tkCode
	}
	if envErr := okxEnvelopeErrCode(tickerResp.Code); envErr != "" {
		return out, envErr
	}
	if len(tickerResp.Data) == 0 {
		return out, "bad_response"
	}
	if oiCode != "" {
		return out, oiCode
	}
	if envErr := okxEnvelopeErrCode(oiResp.Code); envErr != "" {
		return out, envErr
	}
	if len(oiResp.Data) == 0 {
		return out, "bad_response"
	}
	if fundCode != "" {
		return out, fundCode
	}
	if envErr := okxEnvelopeErrCode(fundResp.Code); envErr != "" {
		return out, envErr
	}
	if len(fundResp.Data) == 0 {
		return out, "bad_response"
	}

	mark, okMark := parseBtcFloat(tickerResp.Data[0].Last)
	volBTC, okVol := parseBtcFloat(tickerResp.Data[0].VolCcy24h)
	oiUSD, okOIUSD := parseBtcFloat(oiResp.Data[0].OIUsd)
	oiBTC, okOIBTC := parseBtcFloat(oiResp.Data[0].OICcy)
	if !okMark || mark <= 0 || !okVol || !okOIUSD {
		return out, "bad_response"
	}
	if !okOIBTC || oiBTC <= 0 {
		oiBTC = oiUSD / mark
	}

	out.MarkPrice = mark
	out.Deriv24hUSD = btcFloatPtr(volBTC * mark)
	out.OIUSD = btcFloatPtr(oiUSD)
	out.OIBTC = btcFloatPtr(oiBTC)
	out.PerpOIUSD = btcFloatPtr(oiUSD)

	intervalHours := 8.0
	ft, err1 := strconv.ParseInt(strings.TrimSpace(fundResp.Data[0].FundingTime), 10, 64)
	nft, err2 := strconv.ParseInt(strings.TrimSpace(fundResp.Data[0].NextFundingTime), 10, 64)
	if err1 == nil && err2 == nil && nft > ft {
		h := float64(nft-ft) / 3_600_000.0
		if h >= 1 && h <= 24 {
			intervalHours = h
		}
	}
	out.IntervalHours = intervalHours

	if rate, ok := parseBtcFloat(fundResp.Data[0].FundingRate); ok {
		out.Funding8hPct = btcFloatPtr(rate * (8.0 / intervalHours) * 100.0)
		out.FundingAPRPct = btcFloatPtr(fundingAPR(rate, intervalHours))
	}
	if prem, ok := parseBtcFloat(fundResp.Data[0].Premium); ok {
		out.PremiumPct = btcFloatPtr(prem * 100.0)
	}

	// Best-effort inverse perpetual BTC-USD-SWAP (instId-checked so path-only mocks don't double-count).
	if invTkCode == "" &&
		okxEnvelopeErrCode(invTk.Code) == "" && len(invTk.Data) > 0 &&
		strings.EqualFold(invTk.Data[0].InstID, "BTC-USD-SWAP") &&
		invOICode == "" &&
		okxEnvelopeErrCode(invOI.Code) == "" && len(invOI.Data) > 0 &&
		strings.EqualFold(invOI.Data[0].InstID, "BTC-USD-SWAP") {
		invPx, _ := parseBtcFloat(invTk.Data[0].Last)
		if invPx <= 0 {
			invPx = mark
		}
		if invVolBTC, ok := parseBtcFloat(invTk.Data[0].VolCcy24h); ok && invVolBTC > 0 {
			out.Deriv24hUSD = btcFloatPtr(*out.Deriv24hUSD + invVolBTC*invPx)
		}
		if invOIUSD, ok := parseBtcFloat(invOI.Data[0].OIUsd); ok && invOIUSD > 0 {
			invOIBTC, okB := parseBtcFloat(invOI.Data[0].OICcy)
			if !okB || invOIBTC <= 0 {
				invOIBTC = invOIUSD / invPx
			}
			out.OIUSD = btcFloatPtr(*out.OIUSD + invOIUSD)
			out.OIBTC = btcFloatPtr(*out.OIBTC + invOIBTC)
			if invFundCode == "" &&
				okxEnvelopeErrCode(invFund.Code) == "" && len(invFund.Data) > 0 &&
				strings.EqualFold(invFund.Data[0].InstID, "BTC-USD-SWAP") {
				if rInv, okR := parseBtcFloat(invFund.Data[0].FundingRate); okR && out.FundingAPRPct != nil && out.PerpOIUSD != nil {
					invH := 8.0
					if ft2, e1 := strconv.ParseInt(strings.TrimSpace(invFund.Data[0].FundingTime), 10, 64); e1 == nil {
						if nft2, e2 := strconv.ParseInt(strings.TrimSpace(invFund.Data[0].NextFundingTime), 10, 64); e2 == nil && nft2 > ft2 {
							if h := float64(nft2-ft2) / 3_600_000.0; h >= 1 && h <= 24 {
								invH = h
							}
						}
					}
					prevOI := *out.PerpOIUSD
					newOI := prevOI + invOIUSD
					out.FundingAPRPct = btcFloatPtr((*out.FundingAPRPct*prevOI + fundingAPR(rInv, invH)*invOIUSD) / newOI)
					out.Funding8hPct = btcFloatPtr((*out.Funding8hPct*prevOI + (rInv*(8.0/invH)*100.0)*invOIUSD) / newOI)
					out.PerpOIUSD = btcFloatPtr(newOI)
				}
			}
		}
	}
	return out, ""
}

// fetchOKXRubikHistory fetches OKX's 180-day daily contract OI and volume series.
func fetchOKXRubikHistory(ctx context.Context, baseURL string) ([]BtcOKXRubikPoint, string) {
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		base = btcOKXBaseURL
	}
	var raw struct {
		Code string     `json:"code"`
		Data [][]string `json:"data"`
	}
	if code := btcGetJSON(ctx, base+"/api/v5/rubik/stat/contracts/open-interest-volume?ccy=BTC&period=1D", btcDefaultMaxBody, &raw); code != "" {
		return nil, code
	}
	if envErr := okxEnvelopeErrCode(raw.Code); envErr != "" {
		return nil, envErr
	}
	if len(raw.Data) == 0 {
		return nil, "empty_response"
	}
	out := make([]BtcOKXRubikPoint, 0, len(raw.Data))
	for _, row := range raw.Data {
		if len(row) < 3 {
			continue
		}
		tsMs, err := strconv.ParseInt(row[0], 10, 64)
		if err != nil {
			continue
		}
		oiUSD, ok1 := parseBtcFloat(row[1])
		volUSD, ok2 := parseBtcFloat(row[2])
		if !ok1 || !ok2 {
			continue
		}
		out = append(out, BtcOKXRubikPoint{
			Date:         time.UnixMilli(tsMs).UTC().Format("2006-01-02"),
			OIUSD:        oiUSD,
			Volume24hUSD: volUSD,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Date < out[j].Date
	})
	return out, ""
}

// -----------------------------------------------------------------------------
// 3. Coinbase adapter (US CDE BTC futures & perpetual-style contracts)
// -----------------------------------------------------------------------------

type coinbaseAdapter struct {
	cdeProductsURL string
}

func newCoinbaseAdapter() *coinbaseAdapter {
	return &coinbaseAdapter{cdeProductsURL: btcCoinbaseCDEProductsURL}
}

func (a *coinbaseAdapter) ID() string { return "coinbase" }

type cbCDEProduct struct {
	ProductID            string `json:"product_id"`
	Price                string `json:"price"`
	Volume24h            string `json:"volume_24h"`
	FutureProductDetails struct {
		ContractRootUnit string `json:"contract_root_unit"`
		ContractSize     string `json:"contract_size"`
		OpenInterest     string `json:"open_interest"`
		FundingRate      string `json:"funding_rate"`
		FundingInterval  string `json:"funding_interval"`
		IndexPrice       string `json:"index_price"`
	} `json:"future_product_details"`
}

func (a *coinbaseAdapter) Fetch(ctx context.Context) (btcVenueDeriv, string) {
	out := btcVenueDeriv{Venue: "coinbase", Kind: "cex_us", IntervalHours: 1}
	u := a.cdeProductsURL
	if u == "" {
		u = btcCoinbaseCDEProductsURL
	}
	var resp struct {
		Products []cbCDEProduct `json:"products"`
		cbCDEProduct
	}
	if code := btcGetJSON(ctx, u, btcDefaultMaxBody, &resp); code != "" {
		return out, code
	}
	products := resp.Products
	if len(products) == 0 && resp.ProductID != "" {
		products = []cbCDEProduct{resp.cbCDEProduct}
	}

	var hasPerpRef bool
	for _, p := range products {
		if strings.ToUpper(strings.TrimSpace(p.FutureProductDetails.ContractRootUnit)) != "BTC" {
			continue
		}
		px, _ := parseBtcFloat(p.Price)
		idx, _ := parseBtcFloat(p.FutureProductDetails.IndexPrice)
		_, isPerp := parseBtcFloat(p.FutureProductDetails.FundingRate)
		if isPerp && !hasPerpRef {
			if px > 0 {
				out.MarkPrice = px
			}
			if idx > 0 {
				out.IndexPrice = idx
			}
			if px > 0 || idx > 0 {
				hasPerpRef = true
			}
		} else if !hasPerpRef && px > 0 && out.MarkPrice <= 0 {
			out.MarkPrice = px
		}
	}

	var (
		totalOIBTC, totalOIUSD, totalVolUSD float64
		hasOI, hasVol                       bool
		fundSumAPR, fundSum8h, fundOI       float64
	)
	for _, p := range products {
		root := strings.ToUpper(strings.TrimSpace(p.FutureProductDetails.ContractRootUnit))
		if root != "BTC" {
			continue
		}
		px, _ := parseBtcFloat(p.Price)
		sz, okSz := parseBtcFloat(p.FutureProductDetails.ContractSize)
		if !okSz || sz <= 0 {
			sz = btcDefaultCDESizeBTC
		}
		var prodOIUSD float64
		if oiC, ok := parseBtcFloat(p.FutureProductDetails.OpenInterest); ok && oiC >= 0 {
			oiBTC := oiC * sz
			totalOIBTC += oiBTC
			hasOI = true
			refPx := px
			if refPx <= 0 {
				refPx = out.MarkPrice
			}
			if refPx > 0 {
				prodOIUSD = oiBTC * refPx
				totalOIUSD += prodOIUSD
			}
		}
		if volC, ok := parseBtcFloat(p.Volume24h); ok && volC > 0 && px > 0 {
			totalVolUSD += volC * sz * px
			hasVol = true
		}
		if rate, ok := parseBtcFloat(p.FutureProductDetails.FundingRate); ok {
			ih := parseCoinbaseFundingIntervalHours(p.FutureProductDetails.FundingInterval)
			out.IntervalHours = ih
			apr := fundingAPR(rate, ih)
			f8h := rate * (8.0 / ih) * 100.0
			if prodOIUSD > 0 {
				fundSumAPR += apr * prodOIUSD
				fundSum8h += f8h * prodOIUSD
				fundOI += prodOIUSD
			} else if out.FundingAPRPct == nil {
				out.Funding8hPct = btcFloatPtr(f8h)
				out.FundingAPRPct = btcFloatPtr(apr)
			}
		}
	}
	if !hasOI && !hasVol && out.FundingAPRPct == nil {
		return out, "bad_response"
	}
	if fundOI > 0 {
		out.PerpOIUSD = btcFloatPtr(fundOI)
		out.FundingAPRPct = btcFloatPtr(fundSumAPR / fundOI)
		out.Funding8hPct = btcFloatPtr(fundSum8h / fundOI)
	}
	if out.MarkPrice > 0 && out.IndexPrice > 0 {
		out.PremiumPct = btcFloatPtr((out.MarkPrice/out.IndexPrice - 1.0) * 100.0)
	}
	if hasOI {
		out.CDEOIBTC = btcFloatPtr(totalOIBTC)
		out.OIBTC = btcFloatPtr(totalOIBTC)
		if totalOIUSD > 0 {
			out.CDEOIUSD = btcFloatPtr(totalOIUSD)
			out.OIUSD = btcFloatPtr(totalOIUSD)
		}
	}
	if hasVol {
		out.CDEVol24hUSD = btcFloatPtr(totalVolUSD)
		out.Deriv24hUSD = btcFloatPtr(totalVolUSD)
	}
	return out, ""
}

func parseCoinbaseFundingIntervalHours(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 1.0
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d.Hours()
	}
	if secs, ok := parseFiniteFloat(strings.TrimSuffix(raw, "s")); ok && secs > 0 {
		return secs / 3600.0
	}
	return 1.0
}

// -----------------------------------------------------------------------------
// 4. Kraken Futures adapter (PF_XBTUSD perpetual + FF_XBTUSD_* dated futures)
// -----------------------------------------------------------------------------

type krakenAdapter struct {
	tickersURL string
	now        func() time.Time
}

func newKrakenAdapter(now func() time.Time) *krakenAdapter {
	if now == nil {
		now = time.Now
	}
	return &krakenAdapter{
		tickersURL: btcKrakenFuturesTickURL,
		now:        now,
	}
}

func (a *krakenAdapter) ID() string { return "kraken" }

func (a *krakenAdapter) Fetch(ctx context.Context) (btcVenueDeriv, string) {
	out := btcVenueDeriv{Venue: "kraken", Kind: "cex_us", IntervalHours: 1}
	u := a.tickersURL
	if u == "" {
		u = btcKrakenFuturesTickURL
	}
	var resp struct {
		Result  string `json:"result"`
		Tickers []struct {
			Symbol              string  `json:"symbol"`
			Tag                 string  `json:"tag"`
			Pair                string  `json:"pair"`
			MarkPrice           float64 `json:"markPrice"`
			IndexPrice          float64 `json:"indexPrice"`
			Vol24h              float64 `json:"vol24h"`
			VolumeQuote         float64 `json:"volumeQuote"`
			OpenInterest        float64 `json:"openInterest"`
			FundingRate         float64 `json:"fundingRate"`
			RelativeFundingRate float64 `json:"relativeFundingRate"`
			MaturityTime        string  `json:"maturityTime"`
			Suspended           bool    `json:"suspended"`
		} `json:"tickers"`
	}
	if code := btcGetJSON(ctx, u, btcDefaultMaxBody, &resp); code != "" {
		return out, code
	}
	if resp.Result != "" && !strings.EqualFold(resp.Result, "success") {
		return out, "bad_response"
	}

	now := a.now().UTC()
	var totalVolUSD, totalOIUSD, totalOIBTC float64
	var foundPerp bool

	for _, tk := range resp.Tickers {
		if tk.Suspended || tk.MarkPrice <= 0 {
			continue
		}
		sym := strings.ToUpper(strings.TrimSpace(tk.Symbol))
		if sym != "PF_XBTUSD" && !strings.HasPrefix(sym, "FF_XBTUSD_") {
			continue
		}
		volUSD := tk.VolumeQuote
		if volUSD <= 0 && tk.Vol24h > 0 {
			volUSD = tk.Vol24h * tk.MarkPrice
		}
		oiBTC := tk.OpenInterest
		oiUSD := oiBTC * tk.MarkPrice

		totalVolUSD += volUSD
		totalOIBTC += oiBTC
		totalOIUSD += oiUSD

		if sym == "PF_XBTUSD" {
			foundPerp = true
			out.MarkPrice = tk.MarkPrice
			out.IndexPrice = tk.IndexPrice
			out.PerpOIUSD = btcFloatPtr(oiUSD)
			out.Funding8hPct = btcFloatPtr(tk.RelativeFundingRate * 8.0 * 100.0)
			out.FundingAPRPct = btcFloatPtr(fundingAPR(tk.RelativeFundingRate, 1.0))
			if tk.IndexPrice > 0 {
				out.PremiumPct = btcFloatPtr((tk.MarkPrice/tk.IndexPrice - 1.0) * 100.0)
			}
			continue
		}

		if exp, ok := parseKrakenFutureExpiry(sym, tk.MaturityTime); ok && exp.After(now) && tk.IndexPrice > 0 {
			days := exp.Sub(now).Hours() / 24.0
			if days >= btcMinBasisDaysToExpiry {
				out.BasisPoints = append(out.BasisPoints, BtcBasisPoint{
					Venue:        "kraken",
					Instrument:   sym,
					Expiry:       exp.Format(time.RFC3339),
					DaysToExpiry: days,
					FuturePrice:  tk.MarkPrice,
					SpotIndex:    tk.IndexPrice,
					BasisAPRPct:  basisAPR(tk.MarkPrice, tk.IndexPrice, days),
					OIUSD:        oiUSD,
					Volume24hUSD: volUSD,
				})
			}
		}
	}

	if !foundPerp {
		return out, "bad_response"
	}
	out.Deriv24hUSD = btcFloatPtr(totalVolUSD)
	out.OIUSD = btcFloatPtr(totalOIUSD)
	out.OIBTC = btcFloatPtr(totalOIBTC)
	return out, ""
}

func parseKrakenFutureExpiry(symbol, maturityTime string) (time.Time, bool) {
	if maturityTime != "" {
		if t, err := time.Parse(time.RFC3339, maturityTime); err == nil {
			return t.UTC(), true
		}
	}
	// FF_XBTUSD_YYMMDD settles at 08:00 UTC (confirmed via Kraken /derivatives/api/v3/instruments).
	parts := strings.Split(symbol, "_")
	if len(parts) == 3 && len(parts[2]) == 6 {
		if d, err := time.Parse("060102", parts[2]); err == nil {
			return time.Date(d.Year(), d.Month(), d.Day(), 8, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

// -----------------------------------------------------------------------------
// 5. Hyperliquid adapter (POST /info metaAndAssetCtxs)
// -----------------------------------------------------------------------------

type hyperliquidAdapter struct {
	infoURL string
}

func newHyperliquidAdapter() *hyperliquidAdapter {
	return &hyperliquidAdapter{infoURL: btcHyperliquidInfoURL}
}

func (a *hyperliquidAdapter) ID() string { return "hyperliquid" }

func (a *hyperliquidAdapter) Fetch(ctx context.Context) (btcVenueDeriv, string) {
	out := btcVenueDeriv{Venue: "hyperliquid", Kind: "dex", IntervalHours: 1}
	u := a.infoURL
	if u == "" {
		u = btcHyperliquidInfoURL
	}

	var raw []json.RawMessage
	if code := btcPostJSON(ctx, u, map[string]string{"type": "metaAndAssetCtxs"}, btcDefaultMaxBody, &raw); code != "" {
		return out, code
	}
	if len(raw) < 2 {
		return out, "bad_response"
	}

	var meta struct {
		Universe []struct {
			Name string `json:"name"`
		} `json:"universe"`
	}
	if err := json.Unmarshal(raw[0], &meta); err != nil {
		return out, "bad_response"
	}

	var ctxs []struct {
		Funding      string `json:"funding"`
		OpenInterest string `json:"openInterest"`
		DayNtlVlm    string `json:"dayNtlVlm"`
		Premium      string `json:"premium"`
		OraclePx     string `json:"oraclePx"`
		MarkPx       string `json:"markPx"`
	}
	if err := json.Unmarshal(raw[1], &ctxs); err != nil {
		return out, "bad_response"
	}

	btcIdx := -1
	for i, u := range meta.Universe {
		if strings.EqualFold(u.Name, "BTC") {
			btcIdx = i
			break
		}
	}
	if btcIdx < 0 || btcIdx >= len(ctxs) {
		return out, "bad_response"
	}

	c := ctxs[btcIdx]
	mark, okMark := parseBtcFloat(c.MarkPx)
	oracle, _ := parseBtcFloat(c.OraclePx)
	oiBTC, okOI := parseBtcFloat(c.OpenInterest)
	volUSD, okVol := parseBtcFloat(c.DayNtlVlm)
	if !okMark || mark <= 0 || !okOI || !okVol {
		return out, "bad_response"
	}

	out.MarkPrice = mark
	out.IndexPrice = oracle
	out.Deriv24hUSD = btcFloatPtr(volUSD)
	out.OIBTC = btcFloatPtr(oiBTC)
	out.OIUSD = btcFloatPtr(oiBTC * mark)
	out.PerpOIUSD = btcFloatPtr(oiBTC * mark)

	if rate, ok := parseBtcFloat(c.Funding); ok {
		out.Funding8hPct = btcFloatPtr(rate * 8.0 * 100.0)
		out.FundingAPRPct = btcFloatPtr(fundingAPR(rate, 1.0))
	}
	if prem, ok := parseBtcFloat(c.Premium); ok {
		out.PremiumPct = btcFloatPtr(prem * 100.0)
	} else if oracle > 0 {
		out.PremiumPct = btcFloatPtr((mark/oracle - 1.0) * 100.0)
	}
	return out, ""
}

// -----------------------------------------------------------------------------
// 6. Deribit adapter (BTC-PERPETUAL, dated futures, DVOL)
// -----------------------------------------------------------------------------

type deribitAdapter struct {
	baseURL string
	now     func() time.Time
}

func newDeribitAdapter(now func() time.Time) *deribitAdapter {
	if now == nil {
		now = time.Now
	}
	return &deribitAdapter{
		baseURL: btcDeribitBaseURL,
		now:     now,
	}
}

func (a *deribitAdapter) ID() string { return "deribit" }

// parseDeribitExpiry parses instrument names like "BTC-25DEC26" or "BTC-5NOV26"
// into their 08:00 UTC settlement timestamp.
func parseDeribitExpiry(instrument string) (time.Time, bool) {
	parts := strings.Split(strings.ToUpper(strings.TrimSpace(instrument)), "-")
	if len(parts) != 2 || parts[0] != "BTC" || parts[1] == "PERPETUAL" {
		return time.Time{}, false
	}
	code := parts[1]
	if len(code) == 6 {
		code = "0" + code
	}
	if len(code) != 7 {
		return time.Time{}, false
	}
	day, err1 := strconv.Atoi(code[:2])
	monStr := code[2:5]
	yr, err2 := strconv.Atoi(code[5:7])
	if err1 != nil || err2 != nil {
		return time.Time{}, false
	}
	months := map[string]time.Month{
		"JAN": time.January, "FEB": time.February, "MAR": time.March,
		"APR": time.April, "MAY": time.May, "JUN": time.June,
		"JUL": time.July, "AUG": time.August, "SEP": time.September,
		"OCT": time.October, "NOV": time.November, "DEC": time.December,
	}
	mon, ok := months[monStr]
	if !ok {
		return time.Time{}, false
	}
	t := time.Date(2000+yr, mon, day, 8, 0, 0, 0, time.UTC)
	if t.Day() != day || t.Month() != mon {
		return time.Time{}, false
	}
	return t, true
}

func (a *deribitAdapter) Fetch(ctx context.Context) (btcVenueDeriv, string) {
	out := btcVenueDeriv{Venue: "deribit", Kind: "cex_offshore", IntervalHours: 8}
	base := strings.TrimRight(a.baseURL, "/")
	if base == "" {
		base = btcDeribitBaseURL
	}

	var perpResp struct {
		Result struct {
			InstrumentName string  `json:"instrument_name"`
			MarkPrice      float64 `json:"mark_price"`
			IndexPrice     float64 `json:"index_price"`
			OpenInterest   float64 `json:"open_interest"`
			Funding8h      float64 `json:"funding_8h"`
			Stats          struct {
				VolumeUSD float64 `json:"volume_usd"`
			} `json:"stats"`
		} `json:"result"`
	}
	var bookResp struct {
		Result []struct {
			InstrumentName         string  `json:"instrument_name"`
			MarkPrice              float64 `json:"mark_price"`
			EstimatedDeliveryPrice float64 `json:"estimated_delivery_price"`
			OpenInterest           float64 `json:"open_interest"`
			VolumeUSD              float64 `json:"volume_usd"`
		} `json:"result"`
	}
	var usdcBookResp struct {
		Result []struct {
			InstrumentName string   `json:"instrument_name"`
			MarkPrice      float64  `json:"mark_price"`
			OpenInterest   float64  `json:"open_interest"`
			VolumeUSD      float64  `json:"volume_usd"`
			Funding8h      *float64 `json:"funding_8h"`
		} `json:"result"`
	}

	var (
		wg                               sync.WaitGroup
		perpCode, bookCode, usdcBookCode string
	)
	wg.Go(func() { perpCode = btcGetJSON(ctx, base+"/public/ticker?instrument_name=BTC-PERPETUAL", btcDefaultMaxBody, &perpResp) })
	wg.Go(func() { bookCode = btcGetJSON(ctx, base+"/public/get_book_summary_by_currency?currency=BTC&kind=future", btcDefaultMaxBody, &bookResp) })
	wg.Go(func() { usdcBookCode = btcGetJSON(ctx, base+"/public/get_book_summary_by_currency?currency=USDC&kind=future", btcDefaultMaxBody, &usdcBookResp) })
	wg.Wait()

	if perpCode != "" {
		return out, perpCode
	}
	r := perpResp.Result
	if r.MarkPrice <= 0 {
		return out, "bad_response"
	}

	out.MarkPrice = r.MarkPrice
	out.IndexPrice = r.IndexPrice
	out.Funding8hPct = btcFloatPtr(r.Funding8h * 100.0)
	out.FundingAPRPct = btcFloatPtr(fundingAPR(r.Funding8h, 8.0))
	if r.IndexPrice > 0 {
		out.PremiumPct = btcFloatPtr((r.MarkPrice/r.IndexPrice - 1.0) * 100.0)
	}

	totalVolUSD := r.Stats.VolumeUSD
	totalOIUSD := r.OpenInterest
	perpOIUSD := r.OpenInterest
	fundWeightedAPR := fundingAPR(r.Funding8h, 8.0) * r.OpenInterest
	fundWeighted8h := (r.Funding8h * 100.0) * r.OpenInterest

	now := a.now().UTC()
	if bookCode == "" {
		for _, item := range bookResp.Result {
			if strings.EqualFold(item.InstrumentName, "BTC-PERPETUAL") {
				continue
			}
			exp, ok := parseDeribitExpiry(item.InstrumentName)
			if !ok || !exp.After(now) || item.MarkPrice <= 0 {
				continue
			}
			spot := item.EstimatedDeliveryPrice
			if spot <= 0 {
				spot = r.IndexPrice
			}
			if spot <= 0 {
				continue
			}
			days := exp.Sub(now).Hours() / 24.0
			if days <= 0 {
				continue
			}
			totalOIUSD += item.OpenInterest
			totalVolUSD += item.VolumeUSD
			if days < btcMinBasisDaysToExpiry {
				continue
			}
			out.BasisPoints = append(out.BasisPoints, BtcBasisPoint{
				Venue:        "deribit",
				Instrument:   item.InstrumentName,
				Expiry:       exp.Format(time.RFC3339),
				DaysToExpiry: days,
				FuturePrice:  item.MarkPrice,
				SpotIndex:    spot,
				BasisAPRPct:  basisAPR(item.MarkPrice, spot, days),
				OIUSD:        item.OpenInterest,
				Volume24hUSD: item.VolumeUSD,
			})
		}
	}

	if usdcBookCode == "" {
		for _, item := range usdcBookResp.Result {
			name := strings.ToUpper(strings.TrimSpace(item.InstrumentName))
			if !strings.HasPrefix(name, "BTC_USDC-") || item.MarkPrice <= 0 {
				continue
			}
			itemOIUSD := item.OpenInterest * item.MarkPrice
			totalOIUSD += itemOIUSD
			totalVolUSD += item.VolumeUSD
			if name == "BTC_USDC-PERPETUAL" && item.Funding8h != nil && itemOIUSD > 0 {
				perpOIUSD += itemOIUSD
				fundWeightedAPR += fundingAPR(*item.Funding8h, 8.0) * itemOIUSD
				fundWeighted8h += (*item.Funding8h * 100.0) * itemOIUSD
			}
		}
	}
	if perpOIUSD > 0 {
		out.PerpOIUSD = btcFloatPtr(perpOIUSD)
		out.FundingAPRPct = btcFloatPtr(fundWeightedAPR / perpOIUSD)
		out.Funding8hPct = btcFloatPtr(fundWeighted8h / perpOIUSD)
	}

	out.Deriv24hUSD = btcFloatPtr(totalVolUSD)
	out.OIUSD = btcFloatPtr(totalOIUSD)
	out.OIBTC = btcFloatPtr(totalOIUSD / r.MarkPrice)
	return out, ""
}

// fetchDeribitDVOL fetches daily DVOL candles over the last days window.
func fetchDeribitDVOL(ctx context.Context, baseURL string, now time.Time, days int) ([]BtcDVOLPoint, string) {
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		base = btcDeribitBaseURL
	}
	if days <= 0 {
		days = 365
	}
	endMs := now.UTC().UnixMilli()
	startMs := now.UTC().AddDate(0, 0, -days).UnixMilli()
	u := fmt.Sprintf("%s/public/get_volatility_index_data?currency=BTC&resolution=86400&start_timestamp=%d&end_timestamp=%d", base, startMs, endMs)

	var resp struct {
		Result struct {
			Data [][]float64 `json:"data"`
		} `json:"result"`
	}
	if code := btcGetJSON(ctx, u, btcDefaultMaxBody, &resp); code != "" {
		return nil, code
	}
	out := make([]BtcDVOLPoint, 0, len(resp.Result.Data))
	for _, row := range resp.Result.Data {
		if len(row) < 5 {
			continue
		}
		ts := time.UnixMilli(int64(row[0])).UTC().Format("2006-01-02")
		out = append(out, BtcDVOLPoint{
			Date:  ts,
			Open:  row[1],
			High:  row[2],
			Low:   row[3],
			Close: row[4],
		})
	}
	return out, ""
}
