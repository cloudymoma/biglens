package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	btcLiveStatsKey         = "opendata:bitcoin:live:stats"
	btcLiveDiffKey          = "opendata:bitcoin:live:diff"
	btcLivePools1wKey       = "opendata:bitcoin:live:pools:1w"
	btcFeesStatsKeyFm       = "opendata:bitcoin:fees:stats:%s"
	btcFeesRatesKeyFm       = "opendata:bitcoin:fees:rates:%s"
	btcHoldersCMKey         = "opendata:bitcoin:holders:cm"
	btcHoldersTreasuriesKey = "opendata:bitcoin:holders:treasuries"

	btcLiveStatsTTL   = 30 * time.Second
	btcLiveDiffTTL    = 30 * time.Second
	btcLivePools1wTTL = 10 * time.Minute
	btcFeesTTL        = 60 * time.Second
	btcCoinMetricsTTL = 1 * time.Hour
	btcTreasuriesTTL  = 6 * time.Hour
)

type BtcHoldersData struct {
	AsOf       string                 `json:"as_of"`
	Days       int                    `json:"days"`
	Flows      []BtcExchangeFlowPoint `json:"flows"`
	Treasuries *BtcTreasuriesSummary  `json:"treasuries"`
	Sources    []SourceStatus         `json:"sources"`
}

type BtcFeesData struct {
	AsOf           string                 `json:"as_of"`
	Period         string                 `json:"period"`
	PriceUSD       *float64               `json:"price_usd"`
	Templates      []BtcTxTemplateCost    `json:"templates"`
	Consolidation  BtcConsolidationSignal `json:"consolidation"`
	MempoolHistory []BtcMempoolStatPoint  `json:"mempool_history"`
	BlockFeeRates  []BtcBlockFeeRatePoint `json:"block_fee_rates"`
	Sources        []SourceStatus         `json:"sources"`
}

type BtcOnchainData struct {
	Days    int             `json:"days"`
	Rows    []BtcOnchainDay `json:"rows"`
	Status  BtcBQStatus     `json:"status"`
	Sources []SourceStatus  `json:"sources"`
}

type BtcOnchainHoldersData struct {
	Days          int                   `json:"days"`
	Coinage       []BtcCoinageDay       `json:"coinage"`
	Holders       []BtcHolderDay        `json:"holders"`
	Whales        []BtcWhaleRevival     `json:"whales"`
	CoinageStatus BtcBQStatus           `json:"coinage_status"`
	OnchainStatus BtcBQStatus           `json:"onchain_status"`
	Baseline      BtcBaselineStatus     `json:"baseline"`
	HolderEngine  BtcHolderEngineStatus `json:"holder_engine"`
	PriceCoverage BtcPriceCoverage      `json:"price_coverage"`
	Sources       []SourceStatus        `json:"sources"`
}

type BtcMetaProvider struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Enabled bool   `json:"enabled"`
	License string `json:"license,omitempty"`
}

type BtcMetaCosts struct {
	FirstDayUSD     float64 `json:"first_day_usd"`
	SteadyMonthUSD  float64 `json:"steady_month_usd"`
	UTXOBaselineUSD float64 `json:"utxo_baseline_usd"`
	Rollup1dGiB     float64 `json:"rollup_1d_gib"`
	CoinAgeRunGiB   float64 `json:"coin_age_run_gib"`
	UTXOBaselineGiB float64 `json:"utxo_baseline_gib"`
}

type BtcMetaBigQuery struct {
	Jobs             bool                   `json:"jobs"`
	CoinAgeEnabled   bool                   `json:"coin_age_enabled"`
	DataAvailable    bool                   `json:"data_available"`
	Project          string                 `json:"project"`
	CadenceDays      int                    `json:"cadence_days"`
	BudgetGiB        float64                `json:"budget_gib"`
	MonthBilledGiB   float64                `json:"month_billed_gib"`
	ReservedGiB      float64                `json:"reserved_gib"`
	BudgetUsedBytes  int64                  `json:"budget_used_bytes"`
	BudgetLimitBytes int64                  `json:"budget_limit_bytes"`
	BudgetWarning    string                 `json:"budget_warning,omitempty"`
	BaselineUI       bool                   `json:"baseline_ui"`
	StoppedJobs      []string               `json:"stopped_jobs,omitempty"`
	Statuses         map[string]BtcBQStatus `json:"statuses"`
	Baseline         BtcBaselineStatus      `json:"baseline"`
	Costs            BtcMetaCosts           `json:"costs"`
}

type BtcMetaData struct {
	Providers     []BtcMetaProvider `json:"providers"`
	BigQuery      BtcMetaBigQuery   `json:"bigquery"`
	PriceCoverage BtcPriceCoverage  `json:"price_coverage"`
}

type bitcoinRoute struct {
	Pattern string
	Handler http.HandlerFunc
	Gzip    bool
}

// bitcoinRoutes returns the Bitcoin dashboard route table. Spending-invariant
// tests iterate over this slice so every new route is checked automatically.
func bitcoinRoutes(h *APIHandler) []bitcoinRoute {
	return []bitcoinRoute{
		{Pattern: "/api/opendata/bitcoin/meta", Handler: h.BitcoinMeta, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/live", Handler: h.BitcoinLive, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/overview", Handler: h.BitcoinOverview, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/markets", Handler: h.BitcoinMarkets, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/valuation", Handler: h.BitcoinValuation, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/holders", Handler: h.BitcoinHolders, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/fees", Handler: h.BitcoinFees, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/mining", Handler: h.BitcoinMining, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/onchain", Handler: h.BitcoinOnchain, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/onchain/holders", Handler: h.BitcoinOnchainHolders, Gzip: true},
		{Pattern: "/api/opendata/bitcoin/onchain/baseline", Handler: h.BitcoinBaseline, Gzip: false},
		{Pattern: "/api/opendata/bitcoin/bigquery/estimate", Handler: h.BitcoinBQEstimate, Gzip: false},
		{Pattern: "/api/opendata/bitcoin/bigquery/run", Handler: h.BitcoinBQRun, Gzip: false},
	}
}

func registerBitcoinRoutes(mux *http.ServeMux, h *APIHandler, gzWrap func(http.HandlerFunc) http.Handler, logOnly func(http.Handler) http.Handler) {
	if h == nil || h.btc == nil {
		return
	}
	cop := http.NewCrossOriginProtection()
	for _, rt := range bitcoinRoutes(h) {
		if rt.Gzip {
			mux.Handle(rt.Pattern, gzWrap(rt.Handler))
		} else {
			mux.Handle(rt.Pattern, logOnly(cop.Handler(http.HandlerFunc(rt.Handler))))
		}
	}
}

func (h *APIHandler) btcCachedSource(ctx context.Context, cacheKey string, ttl time.Duration, providerID string, fetch func(context.Context) (any, string)) (any, SourceStatus) {
	s := h.btc
	meta := s.providerMeta(providerID)
	status := SourceStatus{
		ID:      meta.ID,
		Label:   meta.Label,
		License: meta.License,
	}
	if !s.providerEnabled(providerID) {
		status.Status = "disabled"
		return nil, status
	}
	nowStr := s.now().UTC().Format(time.RFC3339)
	v, err := h.cachedFetch(cacheKey, ttl, func() (any, error) {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
		defer cancel()
		val, code := fetch(fctx)
		if code != "" {
			return nil, fmt.Errorf("%s", code)
		}
		s.lastGood.Set(cacheKey, val, nowStr)
		return val, nil
	})
	if err == nil {
		status.Status = "ok"
		if _, asOf, ok := s.lastGood.Get(cacheKey); ok && asOf != "" {
			status.AsOf = asOf
		} else {
			status.AsOf = nowStr
		}
		return v, status
	}
	code := err.Error()
	if prev, asOf, ok := s.lastGood.Get(cacheKey); ok {
		status.Status = "stale"
		status.AsOf = asOf
		status.Error = code
		return prev, status
	}
	switch code {
	case "geo_blocked", "rate_limited":
		status.Status = code
	default:
		status.Status = "error"
	}
	status.Error = code
	return nil, status
}

func (h *APIHandler) BitcoinMeta(w http.ResponseWriter, r *http.Request) {
	if h.btc == nil {
		writeError(w, "bitcoin dashboard disabled", http.StatusNotFound)
		return
	}
	s := h.btc
	s.prices.touchAsync()

	providers := make([]BtcMetaProvider, 0, len(btcProviderRegistry))
	for _, p := range btcProviderRegistry {
		providers = append(providers, BtcMetaProvider{
			ID:      p.ID,
			Label:   p.Label,
			Enabled: s.providerEnabled(p.ID),
			License: p.License,
		})
	}

	budgetGiB := float64(s.settings.BudgetBytes) / float64(1<<30)
	statuses := map[string]BtcBQStatus{
		"btc_onchain": {Job: "btc_onchain", Jobs: s.settings.Jobs, State: "off"},
		"btc_coinage": {Job: "btc_coinage", Jobs: s.settings.Jobs, State: "off"},
	}
	baseline := BtcBaselineStatus{
		AllowUI:         s.settings.BaselineAllowUI,
		MinIntervalDays: int(s.settings.BaselineMinInterval.Hours() / 24),
		CLICommand:      "./biglens-server --bitcoin-utxo-baseline",
	}
	var dataAvailable bool
	var monthBilledGiB, reservedGiB float64
	var budgetUsedBytes int64
	budgetLimitBytes := s.settings.BudgetBytes
	var budgetWarning string
	var stoppedJobs []string

	if s.read != nil {
		ctx := r.Context()
		for _, jobID := range []string{"btc_onchain", "btc_coinage"} {
			if st, err := s.jobStatus(ctx, jobID); err == nil {
				statuses[jobID] = st
				if st.SyncedThrough != "" {
					dataAvailable = true
				}
				if st.State == "stopped" {
					stoppedJobs = append(stoppedJobs, jobID)
				}
			}
		}
		if bs, err := s.read.baselineStatus(ctx); err == nil {
			baseline = bs
			if bs.Available {
				dataAvailable = true
			}
		}
		if b, err := s.read.budget(ctx, s.now().UTC()); err == nil {
			monthBilledGiB = b.MonthBilledGiB
			reservedGiB = b.ReservedGiB
			budgetUsedBytes = b.SettledBytes + b.ReservedBytes
			budgetLimitBytes = b.BudgetBytes
			budgetWarning = b.Warning
		}
	}

	writeJSON(w, BtcMetaData{
		Providers: providers,
		BigQuery: BtcMetaBigQuery{
			Jobs:             s.settings.Jobs,
			CoinAgeEnabled:   s.settings.CoinAgeEnabled,
			DataAvailable:    dataAvailable,
			Project:          s.projectID,
			CadenceDays:      s.settings.CadenceDays,
			BudgetGiB:        budgetGiB,
			MonthBilledGiB:   monthBilledGiB,
			ReservedGiB:      reservedGiB,
			BudgetUsedBytes:  budgetUsedBytes,
			BudgetLimitBytes: budgetLimitBytes,
			BudgetWarning:    budgetWarning,
			BaselineUI:       s.settings.BaselineAllowUI,
			StoppedJobs:      stoppedJobs,
			Statuses:         statuses,
			Baseline:         baseline,
			Costs: BtcMetaCosts{
				FirstDayUSD:     1.49,
				SteadyMonthUSD:  2.88,
				UTXOBaselineUSD: 4.20,
				Rollup1dGiB:     0.65,
				CoinAgeRunGiB:   102.15,
				UTXOBaselineGiB: 687.30,
			},
		},
		PriceCoverage: s.prices.priceCoverage(),
	})
}

func (h *APIHandler) BitcoinLive(w http.ResponseWriter, r *http.Request) {
	if h.btc == nil {
		writeError(w, "bitcoin dashboard disabled", http.StatusNotFound)
		return
	}
	s := h.btc
	s.prices.touchAsync()
	now := s.now().UTC()
	ctx := r.Context()

	var (
		wg       sync.WaitGroup
		memRaw   *btcLiveRaw
		memErr   error
		spotVal  any
		spotSrc  SourceStatus
		diffVal  any
		diffSrc  SourceStatus
		poolsVal any
		poolsSrc SourceStatus
	)

	if s.providerEnabled("mempool") {
		wg.Go(func() { memRaw, memErr = h.gasLiveBtc(r) })
		wg.Go(func() {
			diffVal, diffSrc = h.btcCachedSource(ctx, btcLiveDiffKey, btcLiveDiffTTL, "mempool", func(c context.Context) (any, string) {
				return fetchMempoolDifficultyAdj(c)
			})
		})
		wg.Go(func() {
			poolsVal, poolsSrc = h.btcCachedSource(ctx, btcLivePools1wKey, btcLivePools1wTTL, "mempool", func(c context.Context) (any, string) {
				return fetchMempoolPoolsSummary(c, "1w")
			})
		})
	} else {
		diffSrc = SourceStatus{ID: "mempool", Label: "mempool.space", Status: "disabled", License: "fair use"}
	}

	wg.Go(func() {
		spotVal, spotSrc = h.btcCachedSource(ctx, btcLiveStatsKey, btcLiveStatsTTL, "coinbase", func(c context.Context) (any, string) {
			return fetchCoinbaseBTCStats(c)
		})
	})
	wg.Wait()

	out := BtcLiveData{
		AsOf: now.Format(time.RFC3339),
	}

	if st, ok := spotVal.(*btcSpotStats); ok && st != nil {
		p := st.PriceUSD
		out.PriceUSD = &p
		out.Change24hPct = st.Change24hPct
	} else if s.providerEnabled("mempool") {
		v, _ := h.btcCachedSource(ctx, "opendata:bitcoin:live:mempool_price", btcLiveStatsTTL, "mempool", func(c context.Context) (any, string) {
			return fetchMempoolBTCPrice(c)
		})
		if mp, ok := v.(*float64); ok && mp != nil {
			out.PriceUSD = mp
		}
	}

	if s.providerEnabled("mempool") {
		if memRaw != nil && memErr == nil {
			s.lastGood.Set("opendata:bitcoin:live:memraw", memRaw, out.AsOf)
		} else if prev, _, ok := s.lastGood.Get("opendata:bitcoin:live:memraw"); ok {
			memRaw, _ = prev.(*btcLiveRaw)
		}
	}

	var tipHeight int64
	if memRaw != nil {
		out.NextBlockSatVB = memRaw.Fees.Fastest
		out.NextBlockUSD = btcTxUSD(memRaw.Fees.Fastest, out.PriceUSD)
		out.MempoolVMB = float64(memRaw.Mempool.Vsize) / 1e6
		out.BlocksToClear = float64(memRaw.Mempool.Vsize) / btcBlockVB
		if len(memRaw.Recent) > 0 && memRaw.Recent[0].Height > 0 {
			tipHeight = memRaw.Recent[0].Height
			out.TipHeight = &tipHeight
			out.TipTime = time.Unix(memRaw.Recent[0].Timestamp, 0).UTC().Format(time.RFC3339)
		}
	}

	avgBlockSec := btcDefaultBlockSec
	var remRetarget int64
	if d, ok := diffVal.(*BtcDifficultyAdj); ok && d != nil {
		out.Difficulty = d
		if d.AvgBlockSeconds > 0 {
			avgBlockSec = d.AvgBlockSeconds
		}
		if d.RemainingBlocks > 0 {
			remRetarget = d.RemainingBlocks
		}
	}
	if p, ok := poolsVal.(*btcMempoolPoolsSummary); ok && p != nil {
		hr := p.LastEstimatedHashrate1w
		if hr <= 0 {
			hr = p.LastEstimatedHashrate
		}
		if hr > 0 {
			ehs := hr / 1e18
			out.Hashrate7dEHs = &ehs
		}
	}

	out.Halving = btcHalvingAtEpoch(tipHeight, now, avgBlockSec, remRetarget)
	out.Sources = []SourceStatus{spotSrc, diffSrc}
	if poolsSrc.ID != "" && poolsSrc.Status != "ok" && diffSrc.Status == "ok" {
		out.Sources = append(out.Sources, poolsSrc)
	}
	writeJSON(w, out)
}

func (h *APIHandler) BitcoinBaseline(w http.ResponseWriter, r *http.Request) {
	if h.btc == nil {
		writeError(w, "bitcoin dashboard disabled", http.StatusNotFound)
		return
	}
	s := h.btc
	if r.Method == http.MethodGet {
		if s.read != nil {
			st, err := s.read.baselineStatus(r.Context())
			if err != nil {
				writeError(w, "baseline status unavailable", http.StatusServiceUnavailable)
				return
			}
			st.CMSplyCurBTC = s.latestCMSplyCurBTC()
			writeJSON(w, st)
			return
		}
		writeJSON(w, BtcBaselineStatus{
			AllowUI:         s.settings.BaselineAllowUI,
			MinIntervalDays: int(s.settings.BaselineMinInterval.Hours() / 24),
			CLICommand:      "./biglens-server --bitcoin-utxo-baseline",
			CMSplyCurBTC:    s.latestCMSplyCurBTC(),
		})
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLoopbackRequest(r) {
		writeError(w, "forbidden: BigQuery actions are restricted to loopback requests (127.0.0.1 / ::1)", http.StatusForbidden)
		return
	}
	if !s.settings.BaselineAllowUI {
		writeError(w, "UTXO baseline UI trigger is disabled (set bitcoin.bigquery.utxo_baseline.allow_ui: true or use --bitcoin-utxo-baseline CLI)", http.StatusForbidden)
		return
	}
	if !s.settings.Jobs || s.starter == nil {
		writeError(w, "Bitcoin BigQuery jobs are disabled", http.StatusForbidden)
		return
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if ct != "application/json" || r.Header.Get(btcBQActionHeader) != btcBQActionValue {
		writeError(w, "missing required Content-Type: application/json or X-BigLens-Action: bitcoin-bq header", http.StatusBadRequest)
		return
	}
	var req struct {
		Action string `json:"action"`
		Token  string `json:"token"`
	}
	if r.Body != nil {
		defer r.Body.Close()
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			writeError(w, "invalid request body", http.StatusBadRequest)
			return
		}
	}
	switch req.Action {
	case "dry_run":
		plan, err := s.starter.dryRun(r.Context())
		if err != nil {
			writeBtcBaselineError(w, err)
			return
		}
		writeJSON(w, plan)
	case "confirm":
		if req.Token == "" {
			writeError(w, "missing token", http.StatusBadRequest)
			return
		}
		if err := s.starter.confirm(r.Context(), req.Token); err != nil {
			writeBtcBaselineError(w, err)
			return
		}
		if s.read != nil {
			if st, err := s.read.baselineStatus(r.Context()); err == nil {
				writeJSON(w, st)
				return
			}
		}
		writeJSON(w, BtcBaselineStatus{
			Available:       true,
			Pending:         true,
			AllowUI:         s.settings.BaselineAllowUI,
			MinIntervalDays: int(s.settings.BaselineMinInterval.Hours() / 24),
			CLICommand:      "./biglens-server --bitcoin-utxo-baseline",
		})
	default:
		writeError(w, "invalid action (expected dry_run or confirm)", http.StatusBadRequest)
	}
}

func writeBtcBaselineError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errBtcJobsDisabled):
		writeError(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, errBtcBaselineBadToken):
		writeError(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, errBtcBaselineInterval), errors.Is(err, errBtcBaselineInFlight), errors.Is(err, errBtcOverBudget):
		writeError(w, err.Error(), http.StatusTooManyRequests)
	default:
		slog.Error("bitcoin utxo baseline operation failed", "error", err)
		writeError(w, "UTXO baseline operation failed", http.StatusInternalServerError)
	}
}

func parseBtcDaysParam(r *http.Request, defaultDays int) int {
	raw := r.URL.Query().Get("days")
	if raw == "" {
		return defaultDays
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return defaultDays
	}
	if n < 7 {
		return 7
	}
	if n > 730 {
		return 730
	}
	return n
}

func (h *APIHandler) BitcoinFees(w http.ResponseWriter, r *http.Request) {
	if h.btc == nil {
		writeError(w, "bitcoin dashboard disabled", http.StatusNotFound)
		return
	}
	s := h.btc
	s.prices.touchAsync()
	now := s.now().UTC()
	ctx := r.Context()

	period := r.URL.Query().Get("period")
	switch period {
	case "24h", "1w", "1m":
	default:
		period = "24h"
	}
	ratePeriod := period
	if ratePeriod == "24h" {
		ratePeriod = "1w"
	}

	var (
		wg       sync.WaitGroup
		memRaw   *btcLiveRaw
		memErr   error
		spotVal  any
		spotSrc  SourceStatus
		statsVal any
		statsSrc SourceStatus
		ratesVal any
		ratesSrc SourceStatus
	)

	if s.providerEnabled("mempool") {
		wg.Go(func() { memRaw, memErr = h.gasLiveBtc(r) })
		wg.Go(func() {
			key := fmt.Sprintf(btcFeesStatsKeyFm, period)
			statsVal, statsSrc = h.btcCachedSource(ctx, key, btcFeesTTL, "mempool", func(c context.Context) (any, string) {
				return fetchMempoolStats(c, period)
			})
		})
		wg.Go(func() {
			key := fmt.Sprintf(btcFeesRatesKeyFm, ratePeriod)
			ratesVal, ratesSrc = h.btcCachedSource(ctx, key, btcFeesTTL, "mempool", func(c context.Context) (any, string) {
				return fetchBlockFeeRates(c, ratePeriod)
			})
		})
	} else {
		statsSrc = SourceStatus{ID: "mempool", Label: "mempool.space", Status: "disabled", License: "fair use"}
	}

	wg.Go(func() {
		spotVal, spotSrc = h.btcCachedSource(ctx, btcLiveStatsKey, btcLiveStatsTTL, "coinbase", func(c context.Context) (any, string) {
			return fetchCoinbaseBTCStats(c)
		})
	})
	wg.Wait()

	var priceUSD *float64
	if st, ok := spotVal.(*btcSpotStats); ok && st != nil {
		p := st.PriceUSD
		priceUSD = &p
	} else if s.providerEnabled("mempool") {
		v, _ := h.btcCachedSource(ctx, "opendata:bitcoin:live:mempool_price", btcLiveStatsTTL, "mempool", func(c context.Context) (any, string) {
			return fetchMempoolBTCPrice(c)
		})
		if mp, ok := v.(*float64); ok && mp != nil {
			priceUSD = mp
		}
	}

	if s.providerEnabled("mempool") {
		if memRaw != nil && memErr == nil {
			s.lastGood.Set("opendata:bitcoin:live:memraw", memRaw, now.Format(time.RFC3339))
		} else if prev, _, ok := s.lastGood.Get("opendata:bitcoin:live:memraw"); ok {
			memRaw, _ = prev.(*btcLiveRaw)
		}
	}

	var fastest, halfHour, economy, blocksToClear float64
	if memRaw != nil {
		fastest = memRaw.Fees.Fastest
		halfHour = memRaw.Fees.HalfHour
		economy = memRaw.Fees.Economy
		blocksToClear = float64(memRaw.Mempool.Vsize) / btcBlockVB
	}

	memHistory := []BtcMempoolStatPoint{}
	if pts, ok := statsVal.([]BtcMempoolStatPoint); ok && pts != nil {
		memHistory = pts
	}
	blockRates := []BtcBlockFeeRatePoint{}
	if pts, ok := ratesVal.([]BtcBlockFeeRatePoint); ok && pts != nil {
		blockRates = pts
	}

	memSrc := statsSrc
	if ratesSrc.Status == "error" && memSrc.Status == "ok" {
		memSrc = ratesSrc
	}

	writeJSON(w, BtcFeesData{
		AsOf:           now.Format(time.RFC3339),
		Period:         period,
		PriceUSD:       priceUSD,
		Templates:      computeBtcTxTemplateCosts(fastest, halfHour, economy, priceUSD),
		Consolidation:  consolidationSignal(economy, blocksToClear),
		MempoolHistory: memHistory,
		BlockFeeRates:  blockRates,
		Sources:        []SourceStatus{memSrc, spotSrc},
	})
}

func (h *APIHandler) BitcoinOnchain(w http.ResponseWriter, r *http.Request) {
	if h.btc == nil {
		writeError(w, "bitcoin dashboard disabled", http.StatusNotFound)
		return
	}
	s := h.btc
	days := parseBtcDaysParam(r, 90)
	now := s.now().UTC()
	to := now.Format("2006-01-02")
	from := now.AddDate(0, 0, -days).Format("2006-01-02")

	status := BtcBQStatus{
		Job:   btcOnchainJobID,
		Jobs:  s.settings.Jobs,
		State: "off",
	}
	rows := []BtcOnchainDay{}
	bqSrc := SourceStatus{
		ID:      "bigquery",
		Label:   "BigQuery crypto_bitcoin (SQLite)",
		Status:  "disabled",
		License: "public dataset (CC0)",
	}

	if s.read != nil {
		ctx := r.Context()
		var dbErr error
		if st, err := s.jobStatus(ctx, btcOnchainJobID); err == nil {
			status = st
		} else {
			dbErr = err
		}
		loaded, err := s.read.onchainDays(ctx, from, to)
		if err != nil {
			dbErr = err
		}
		if dbErr != nil {
			bqSrc.Status = "error"
			bqSrc.Error = "unavailable"
		} else if len(loaded) > 0 {
			rows = loaded
			bqSrc.Status = "ok"
			bqSrc.AsOf = loaded[len(loaded)-1].Date
		} else if status.SyncedThrough != "" {
			bqSrc.Status = "ok"
			bqSrc.AsOf = status.SyncedThrough
		} else if s.settings.Jobs {
			bqSrc.Status = "stale"
			bqSrc.Error = status.State
		}
	}

	writeJSON(w, BtcOnchainData{
		Days:    days,
		Rows:    rows,
		Status:  status,
		Sources: []SourceStatus{bqSrc},
	})
}

func (h *APIHandler) BitcoinHolders(w http.ResponseWriter, r *http.Request) {
	if h.btc == nil {
		writeError(w, "bitcoin dashboard disabled", http.StatusNotFound)
		return
	}
	s := h.btc
	s.prices.touchAsync()
	now := s.now().UTC()
	ctx := r.Context()

	days := parseBtcDaysParam(r, 90)
	switch days {
	case 30, 90, 180, 365:
	default:
		if days < 60 {
			days = 30
		} else if days <= 135 {
			days = 90
		} else if days <= 270 {
			days = 180
		} else {
			days = 365
		}
	}

	var (
		wg            sync.WaitGroup
		cmVal         any
		cmSrc         SourceStatus
		treasuriesVal any
		treasuriesSrc SourceStatus
	)

	startDate := now.AddDate(0, 0, -400).Format("2006-01-02")
	wg.Go(func() {
		cmVal, cmSrc = h.btcCachedSource(ctx, btcHoldersCMKey, btcCoinMetricsTTL, "coinmetrics", func(c context.Context) (any, string) {
			return fetchCMAssetMetrics(c, startDate)
		})
	})
	wg.Go(func() {
		treasuriesVal, treasuriesSrc = h.btcCachedSource(ctx, btcHoldersTreasuriesKey, btcTreasuriesTTL, "coingecko", func(c context.Context) (any, string) {
			return fetchCGTreasuries(c)
		})
	})
	wg.Wait()

	flows := []BtcExchangeFlowPoint{}
	if rows, ok := cmVal.([]BtcCMMetricRow); ok && len(rows) > 0 {
		flows = cmRowsToExchangeFlows(rows, days, now)
	}
	var treasuries *BtcTreasuriesSummary
	if t, ok := treasuriesVal.(*BtcTreasuriesSummary); ok {
		treasuries = t
	}

	writeJSON(w, BtcHoldersData{
		AsOf:       now.Format(time.RFC3339),
		Days:       days,
		Flows:      flows,
		Treasuries: treasuries,
		Sources:    []SourceStatus{cmSrc, treasuriesSrc},
	})
}

func (s *bitcoinService) latestCMSplyCurBTC() *float64 {
	if s == nil || s.lastGood == nil {
		return nil
	}
	v, _, ok := s.lastGood.Get(btcHoldersCMKey)
	if !ok {
		return nil
	}
	rows, ok := v.([]BtcCMMetricRow)
	if !ok {
		return nil
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].SplyCur != nil && *rows[i].SplyCur > 0 {
			val := *rows[i].SplyCur
			return &val
		}
	}
	return nil
}

func (h *APIHandler) BitcoinOnchainHolders(w http.ResponseWriter, r *http.Request) {
	if h.btc == nil {
		writeError(w, "bitcoin dashboard disabled", http.StatusNotFound)
		return
	}
	s := h.btc
	s.prices.touchAsync()
	days := parseBtcDaysParam(r, 90)
	now := s.now().UTC()
	to := now.Format("2006-01-02")
	from := now.AddDate(0, 0, -days).Format("2006-01-02")

	coinageStatus := BtcBQStatus{
		Job:   btcCoinageJobID,
		Jobs:  s.settings.Jobs,
		State: "off",
	}
	onchainStatus := BtcBQStatus{
		Job:   btcOnchainJobID,
		Jobs:  s.settings.Jobs,
		State: "off",
	}
	baseline := BtcBaselineStatus{
		AllowUI:         s.settings.BaselineAllowUI,
		MinIntervalDays: int(s.settings.BaselineMinInterval.Hours() / 24),
		CLICommand:      "./biglens-server --bitcoin-utxo-baseline",
		CMSplyCurBTC:    s.latestCMSplyCurBTC(),
	}
	holderEngine := BtcHolderEngineStatus{State: "ok"}
	coinage := []BtcCoinageDay{}
	holders := []BtcHolderDay{}
	whales := []BtcWhaleRevival{}
	bqSrc := SourceStatus{
		ID:      "bigquery",
		Label:   "BigQuery crypto_bitcoin (SQLite)",
		Status:  "disabled",
		License: "public dataset (CC0)",
	}

	if s.read != nil {
		ctx := r.Context()
		var dbErr error
		if st, err := s.jobStatus(ctx, btcCoinageJobID); err == nil {
			coinageStatus = st
		} else {
			dbErr = err
		}
		if st, err := s.jobStatus(ctx, btcOnchainJobID); err == nil {
			onchainStatus = st
		} else {
			dbErr = err
		}
		if bs, err := s.read.baselineStatus(ctx); err == nil {
			bs.CMSplyCurBTC = s.latestCMSplyCurBTC()
			baseline = bs
		} else {
			dbErr = err
		}
		if he, err := s.read.holderEngineStatus(ctx); err == nil {
			holderEngine = he
		} else {
			dbErr = err
		}
		if cd, err := s.read.coinageDays(ctx, from, to); err != nil {
			dbErr = err
		} else if len(cd) > 0 {
			coinage = cd
			bqSrc.Status = "ok"
			bqSrc.AsOf = cd[len(cd)-1].Date
		}
		if hd, err := s.read.holderDays(ctx, from, to); err != nil {
			dbErr = err
		} else if len(hd) > 0 {
			holders = hd
			bqSrc.Status = "ok"
			if bqSrc.AsOf == "" || hd[len(hd)-1].Date > bqSrc.AsOf {
				bqSrc.AsOf = hd[len(hd)-1].Date
			}
		}
		if wr, err := s.read.whaleRevivals(ctx, from, to); err != nil {
			dbErr = err
		} else if len(wr) > 0 {
			whales = wr
		}
		if dbErr != nil {
			bqSrc.Status = "error"
			bqSrc.Error = "unavailable"
		} else if bqSrc.Status != "ok" {
			if coinageStatus.SyncedThrough != "" {
				bqSrc.Status = "ok"
				bqSrc.AsOf = coinageStatus.SyncedThrough
			} else if baseline.Available {
				bqSrc.Status = "ok"
				bqSrc.AsOf = baseline.AsOf
			} else if s.settings.Jobs {
				bqSrc.Status = "stale"
				bqSrc.Error = coinageStatus.State
			}
		}
	}

	writeJSON(w, BtcOnchainHoldersData{
		Days:          days,
		Coinage:       coinage,
		Holders:       holders,
		Whales:        whales,
		CoinageStatus: coinageStatus,
		OnchainStatus: onchainStatus,
		Baseline:      baseline,
		HolderEngine:  holderEngine,
		PriceCoverage: s.prices.priceCoverage(),
		Sources:       []SourceStatus{bqSrc},
	})
}
