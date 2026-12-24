package main

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

var btcCoinbaseStatsURL = "https://api.exchange.coinbase.com/products/BTC-USD/stats"

type btcSpotStats struct {
	PriceUSD     float64  `json:"price_usd"`
	Change24hPct *float64 `json:"change_24h_pct"`
}

type btcMempoolPool struct {
	PoolID       int64   `json:"poolId"`
	Name         string  `json:"name"`
	Link         string  `json:"link"`
	BlockCount   int64   `json:"blockCount"`
	Rank         int     `json:"rank"`
	EmptyBlocks  int64   `json:"emptyBlocks"`
	Slug         string  `json:"slug"`
	AvgMatchRate float64 `json:"avgMatchRate"`
	AvgFeeDelta  string  `json:"avgFeeDelta"`
}

type btcMempoolPoolsSummary struct {
	Pools                   []btcMempoolPool `json:"pools"`
	BlockCount              int64            `json:"blockCount"`
	LastEstimatedHashrate   float64          `json:"lastEstimatedHashrate"`
	LastEstimatedHashrate3d float64          `json:"lastEstimatedHashrate3d"`
	LastEstimatedHashrate1w float64          `json:"lastEstimatedHashrate1w"`
}

func btcMempoolEndpoint(path string) string {
	base := strings.TrimRight(mempoolBaseURL, "/")
	if base == "" {
		base = defaultMempoolBaseURL
	}
	return base + path
}

func fetchMempoolDifficultyAdj(ctx context.Context) (*BtcDifficultyAdj, string) {
	var raw struct {
		ProgressPercent       float64 `json:"progressPercent"`
		DifficultyChange      float64 `json:"difficultyChange"`
		EstimatedRetargetDate int64   `json:"estimatedRetargetDate"`
		RemainingBlocks       int64   `json:"remainingBlocks"`
		PreviousRetarget      float64 `json:"previousRetarget"`
		NextRetargetHeight    int64   `json:"nextRetargetHeight"`
		TimeAvg               float64 `json:"timeAvg"`
		AdjustedTimeAvg       float64 `json:"adjustedTimeAvg"`
	}
	if code := btcGetJSON(ctx, btcMempoolEndpoint("/api/v1/difficulty-adjustment"), btcDefaultMaxBody, &raw); code != "" {
		return nil, code
	}
	avgMs := raw.AdjustedTimeAvg
	if avgMs <= 0 {
		avgMs = raw.TimeAvg
	}
	avgSec := avgMs / 1000.0
	if avgSec <= 0 {
		avgSec = btcDefaultBlockSec
	}
	var retargetAt string
	if raw.EstimatedRetargetDate > 0 {
		retargetAt = time.UnixMilli(raw.EstimatedRetargetDate).UTC().Format(time.RFC3339)
	}
	return &BtcDifficultyAdj{
		ProgressPct:        raw.ProgressPercent,
		EstChangePct:       raw.DifficultyChange,
		PrevChangePct:      raw.PreviousRetarget,
		RemainingBlocks:    raw.RemainingBlocks,
		EstRetargetAt:      retargetAt,
		NextRetargetHeight: raw.NextRetargetHeight,
		AvgBlockSeconds:    avgSec,
	}, ""
}

func fetchMempoolPoolsSummary(ctx context.Context, period string) (*btcMempoolPoolsSummary, string) {
	if period == "" {
		period = "1w"
	}
	var out btcMempoolPoolsSummary
	if code := btcGetJSON(ctx, btcMempoolEndpoint("/api/v1/mining/pools/"+period), btcDefaultMaxBody, &out); code != "" {
		return nil, code
	}
	return &out, ""
}

func fetchCoinbaseBTCStats(ctx context.Context) (*btcSpotStats, string) {
	var raw struct {
		Open string `json:"open"`
		Last string `json:"last"`
	}
	if code := btcGetJSON(ctx, btcCoinbaseStatsURL, btcDefaultMaxBody, &raw); code != "" {
		return nil, code
	}
	last, ok := parseFiniteFloat(raw.Last)
	if !ok || last <= 0 {
		return nil, "bad_response"
	}
	out := &btcSpotStats{PriceUSD: last}
	if open, ok := parseFiniteFloat(raw.Open); ok && open > 0 {
		chg := (last/open - 1.0) * 100.0
		out.Change24hPct = &chg
	}
	return out, ""
}

func fetchMempoolBTCPrice(ctx context.Context) (*float64, string) {
	var raw struct {
		USD float64 `json:"USD"`
	}
	if code := btcGetJSON(ctx, btcMempoolEndpoint("/api/v1/prices"), btcDefaultMaxBody, &raw); code != "" {
		return nil, code
	}
	if math.IsNaN(raw.USD) || math.IsInf(raw.USD, 0) || raw.USD <= 0 {
		return nil, "bad_response"
	}
	v := raw.USD
	return &v, ""
}

// mempoolStatsFeeLevels is the 39-bucket fee-rate boundary list (sat/vB) from
// mempool.space's frontend/src/app/app.constants.ts (`feeLevels`).
var mempoolStatsFeeLevels = []int{
	0, 1, 2, 3, 4, 5, 6, 8, 10, 12,
	15, 20, 30, 40, 50, 60, 70, 80, 90, 100,
	125, 150, 175, 200, 250, 300, 350, 400, 500, 600,
	700, 800, 900, 1000, 1200, 1400, 1600, 1800, 2000,
}

const (
	btcConsolidationMaxSatVB  = 5.0
	btcConsolidationMaxBlocks = 3.0
)

type BtcTxTemplateCost struct {
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	Vbytes        int64    `json:"vbytes"`
	NextBlockSats int64    `json:"next_block_sats"`
	NextBlockUSD  *float64 `json:"next_block_usd"`
	HalfHourSats  int64    `json:"half_hour_sats"`
	HalfHourUSD   *float64 `json:"half_hour_usd"`
	EconomySats   int64    `json:"economy_sats"`
	EconomyUSD    *float64 `json:"economy_usd"`
}

type BtcConsolidationSignal struct {
	Open             bool    `json:"open"`
	EconomySatVB     float64 `json:"economy_sat_vb"`
	ThresholdSatVB   float64 `json:"threshold_sat_vb"`
	BlocksToClear    float64 `json:"blocks_to_clear"`
	MaxBlocksToClear float64 `json:"max_blocks_to_clear"`
	Reason           string  `json:"reason"`
}

type BtcMempoolStatPoint struct {
	TS            string  `json:"ts"`
	TotalVMB      float64 `json:"total_vmb"`
	Band0To1VMB   float64 `json:"band_0_1_vmb"`
	Band1To2VMB   float64 `json:"band_1_2_vmb"`
	Band2To5VMB   float64 `json:"band_2_5_vmb"`
	Band5To10VMB  float64 `json:"band_5_10_vmb"`
	Band10To50VMB float64 `json:"band_10_50_vmb"`
	Band50PlusVMB float64 `json:"band_50_plus_vmb"`
}

type BtcBlockFeeRatePoint struct {
	TS        string  `json:"ts"`
	AvgHeight int64   `json:"avg_height"`
	P10SatVB  float64 `json:"p10_sat_vb"`
	P25SatVB  float64 `json:"p25_sat_vb"`
	P50SatVB  float64 `json:"p50_sat_vb"`
	P75SatVB  float64 `json:"p75_sat_vb"`
	P90SatVB  float64 `json:"p90_sat_vb"`
}

var btcTxTemplates = []struct {
	ID     string
	Label  string
	Vbytes int64
}{
	{ID: "standard_p2wpkh", Label: "Standard transfer (P2WPKH)", Vbytes: 140},
	{ID: "p2tr_keypath", Label: "P2TR key-path, 1-in / 2-out", Vbytes: 154},
	{ID: "p2wsh_multisig", Label: "P2WSH 2-of-3 multisig, 1-in / 2-out", Vbytes: 201},
	{ID: "p2pkh_legacy", Label: "P2PKH legacy, 1-in / 2-out", Vbytes: 226},
	{ID: "exchange_batch", Label: "Exchange batch payout, 1-in / 50-out P2WPKH", Vbytes: 1629},
	{ID: "utxo_consolidation", Label: "UTXO consolidation, 50-in P2WPKH / 1-out", Vbytes: 3442},
}

func computeBtcTxTemplateCosts(fastest, halfHour, economy float64, priceUSD *float64) []BtcTxTemplateCost {
	satsUSD := func(sats int64) *float64 {
		if priceUSD == nil || *priceUSD <= 0 {
			return nil
		}
		v := (float64(sats) / 1e8) * (*priceUSD)
		return &v
	}
	out := make([]BtcTxTemplateCost, 0, len(btcTxTemplates))
	for _, tpl := range btcTxTemplates {
		vb := float64(tpl.Vbytes)
		nbSats := int64(math.Round(fastest * vb))
		hhSats := int64(math.Round(halfHour * vb))
		ecSats := int64(math.Round(economy * vb))
		out = append(out, BtcTxTemplateCost{
			ID:            tpl.ID,
			Label:         tpl.Label,
			Vbytes:        tpl.Vbytes,
			NextBlockSats: nbSats,
			NextBlockUSD:  satsUSD(nbSats),
			HalfHourSats:  hhSats,
			HalfHourUSD:   satsUSD(hhSats),
			EconomySats:   ecSats,
			EconomyUSD:    satsUSD(ecSats),
		})
	}
	return out
}

func consolidationSignal(economySatVB, blocksToClear float64) BtcConsolidationSignal {
	sig := BtcConsolidationSignal{
		EconomySatVB:     economySatVB,
		ThresholdSatVB:   btcConsolidationMaxSatVB,
		BlocksToClear:    blocksToClear,
		MaxBlocksToClear: btcConsolidationMaxBlocks,
	}
	if economySatVB <= 0 {
		sig.Reason = "Mempool fee telemetry unavailable"
		return sig
	}
	if economySatVB <= btcConsolidationMaxSatVB && blocksToClear <= btcConsolidationMaxBlocks {
		sig.Open = true
		sig.Reason = fmt.Sprintf("Economy fee %.2f sat/vB ≤ %.0f sat/vB and backlog %.1f blocks ≤ %.0f blocks",
			economySatVB, btcConsolidationMaxSatVB, blocksToClear, btcConsolidationMaxBlocks)
		return sig
	}
	if economySatVB > btcConsolidationMaxSatVB {
		sig.Reason = fmt.Sprintf("Economy fee %.2f sat/vB exceeds %.0f sat/vB threshold",
			economySatVB, btcConsolidationMaxSatVB)
		return sig
	}
	sig.Reason = fmt.Sprintf("Mempool backlog %.1f blocks exceeds %.0f-block threshold",
		blocksToClear, btcConsolidationMaxBlocks)
	return sig
}

// foldMempoolStats folds mempool.space's 39-bucket vsizes array (in vbytes)
// into 6 display bands in vMB: [0-1), [1-2), [2-5), [5-10), [10-50), [50+).
func foldMempoolStats(ts string, vsizes []float64) (BtcMempoolStatPoint, error) {
	if len(vsizes) == 0 {
		return BtcMempoolStatPoint{}, fmt.Errorf("vsizes empty")
	}
	pt := BtcMempoolStatPoint{TS: ts}
	for i, vb := range vsizes {
		if vb <= 0 {
			continue
		}
		vmb := vb / 1e6
		pt.TotalVMB += vmb
		if i >= len(mempoolStatsFeeLevels) {
			pt.Band50PlusVMB += vmb
			continue
		}
		lvl := mempoolStatsFeeLevels[i]
		switch {
		case lvl < 1:
			pt.Band0To1VMB += vmb
		case lvl < 2:
			pt.Band1To2VMB += vmb
		case lvl < 5:
			pt.Band2To5VMB += vmb
		case lvl < 10:
			pt.Band5To10VMB += vmb
		case lvl < 50:
			pt.Band10To50VMB += vmb
		default:
			pt.Band50PlusVMB += vmb
		}
	}
	return pt, nil
}

func fetchMempoolStats(ctx context.Context, period string) ([]BtcMempoolStatPoint, string) {
	switch period {
	case "24h", "1w", "1m":
	default:
		period = "24h"
	}
	var raw []struct {
		Added  int64     `json:"added"`
		Vsizes []float64 `json:"vsizes"`
	}
	if code := btcGetJSON(ctx, btcMempoolEndpoint("/api/v1/statistics/"+period), btcDefaultMaxBody, &raw); code != "" {
		return nil, code
	}
	if len(raw) == 0 {
		return nil, "bad_response"
	}
	slices.Reverse(raw)
	slices.SortStableFunc(raw, func(a, b struct {
		Added  int64     `json:"added"`
		Vsizes []float64 `json:"vsizes"`
	}) int {
		if a.Added < b.Added {
			return -1
		}
		if a.Added > b.Added {
			return 1
		}
		return 0
	})
	out := make([]BtcMempoolStatPoint, 0, len(raw))
	for _, r := range raw {
		ts := time.Unix(r.Added, 0).UTC().Format(time.RFC3339)
		pt, err := foldMempoolStats(ts, r.Vsizes)
		if err != nil {
			return nil, "bad_response"
		}
		out = append(out, pt)
	}
	return out, ""
}

func fetchBlockFeeRates(ctx context.Context, period string) ([]BtcBlockFeeRatePoint, string) {
	reqPeriod := period
	switch reqPeriod {
	case "24h", "1w", "1m", "3m":
	default:
		reqPeriod = "1w"
	}
	var raw []struct {
		AvgHeight int64   `json:"avgHeight"`
		Timestamp int64   `json:"timestamp"`
		AvgFee10  float64 `json:"avgFee_10"`
		AvgFee25  float64 `json:"avgFee_25"`
		AvgFee50  float64 `json:"avgFee_50"`
		AvgFee75  float64 `json:"avgFee_75"`
		AvgFee90  float64 `json:"avgFee_90"`
	}
	if code := btcGetJSON(ctx, btcMempoolEndpoint("/api/v1/mining/blocks/fee-rates/"+reqPeriod), btcDefaultMaxBody, &raw); code != "" {
		return nil, code
	}
	if len(raw) == 0 {
		return nil, "bad_response"
	}
	slices.SortFunc(raw, func(a, b struct {
		AvgHeight int64   `json:"avgHeight"`
		Timestamp int64   `json:"timestamp"`
		AvgFee10  float64 `json:"avgFee_10"`
		AvgFee25  float64 `json:"avgFee_25"`
		AvgFee50  float64 `json:"avgFee_50"`
		AvgFee75  float64 `json:"avgFee_75"`
		AvgFee90  float64 `json:"avgFee_90"`
	}) int {
		if a.Timestamp < b.Timestamp {
			return -1
		}
		if a.Timestamp > b.Timestamp {
			return 1
		}
		return 0
	})
	out := make([]BtcBlockFeeRatePoint, 0, len(raw))
	for _, r := range raw {
		out = append(out, BtcBlockFeeRatePoint{
			TS:        time.Unix(r.Timestamp, 0).UTC().Format(time.RFC3339),
			AvgHeight: r.AvgHeight,
			P10SatVB:  r.AvgFee10,
			P25SatVB:  r.AvgFee25,
			P50SatVB:  r.AvgFee50,
			P75SatVB:  r.AvgFee75,
			P90SatVB:  r.AvgFee90,
		})
	}
	return out, ""
}

type btcMempoolHashratePoint struct {
	Timestamp   int64   `json:"timestamp"`
	AvgHashrate float64 `json:"avgHashrate"`
}

type btcMempoolDifficultyPoint struct {
	Time       int64   `json:"time"`
	Height     int64   `json:"height"`
	Difficulty float64 `json:"difficulty"`
	Adjustment float64 `json:"adjustment"`
}

type btcMempoolHashrateResp struct {
	Hashrates         []btcMempoolHashratePoint   `json:"hashrates"`
	Difficulty        []btcMempoolDifficultyPoint `json:"difficulty"`
	CurrentHashrate   float64                     `json:"currentHashrate"`
	CurrentDifficulty float64                     `json:"currentDifficulty"`
}

type btcMempoolBlockRewardPt struct {
	AvgHeight  int64   `json:"avgHeight"`
	Timestamp  int64   `json:"timestamp"`
	AvgRewards float64 `json:"avgRewards"`
}

// BtcRewardStats144 summarizes miner rewards and fee share over the last 144 blocks.
type BtcRewardStats144 struct {
	StartBlock      int64   `json:"start_block"`
	EndBlock        int64   `json:"end_block"`
	TotalRewardSats int64   `json:"total_reward_sats"`
	TotalRewardBTC  float64 `json:"total_reward_btc"`
	TotalFeeSats    int64   `json:"total_fee_sats"`
	TotalFeeBTC     float64 `json:"total_fee_btc"`
	SubsidySats     int64   `json:"subsidy_sats"`
	SubsidyBTC      float64 `json:"subsidy_btc"`
	FeeSharePct     float64 `json:"fee_share_pct"`
	TotalTx         int64   `json:"total_tx"`
}

func normalizeMempoolMiningPeriod(period string) string {
	switch strings.ToLower(strings.TrimSpace(period)) {
	case "3m", "1y", "3y":
		return strings.ToLower(strings.TrimSpace(period))
	default:
		return "1y"
	}
}

func fetchMempoolMiningHashrate(ctx context.Context, period string) (*btcMempoolHashrateResp, string) {
	p := normalizeMempoolMiningPeriod(period)
	var out btcMempoolHashrateResp
	if code := btcGetJSON(ctx, btcMempoolEndpoint("/api/v1/mining/hashrate/"+p), btcDefaultMaxBody, &out); code != "" {
		return nil, code
	}
	return &out, ""
}

func fetchMempoolBlockRewards(ctx context.Context, period string) ([]btcMempoolBlockRewardPt, string) {
	p := normalizeMempoolMiningPeriod(period)
	var out []btcMempoolBlockRewardPt
	if code := btcGetJSON(ctx, btcMempoolEndpoint("/api/v1/mining/blocks/rewards/"+p), btcDefaultMaxBody, &out); code != "" {
		return nil, code
	}
	return out, ""
}

func parseMempoolFlexInt64(v any) int64 {
	switch x := v.(type) {
	case string:
		x = strings.TrimSpace(x)
		if n, err := strconv.ParseInt(x, 10, 64); err == nil {
			return n
		}
		if f, ok := parseFiniteFloat(x); ok && f >= -9e18 && f <= 9e18 {
			return int64(math.Round(f))
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x >= -9e18 && x <= 9e18 {
			return int64(math.Round(x))
		}
	}
	return 0
}

func fetchMempoolRewardStats144(ctx context.Context) (*BtcRewardStats144, string) {
	var raw struct {
		StartBlock  int64 `json:"startBlock"`
		EndBlock    int64 `json:"endBlock"`
		TotalReward any   `json:"totalReward"`
		TotalFee    any   `json:"totalFee"`
		TotalTx     any   `json:"totalTx"`
	}
	if code := btcGetJSON(ctx, btcMempoolEndpoint("/api/v1/mining/reward-stats/144"), btcDefaultMaxBody, &raw); code != "" {
		return nil, code
	}
	rewardSats := parseMempoolFlexInt64(raw.TotalReward)
	feeSats := parseMempoolFlexInt64(raw.TotalFee)
	txs := parseMempoolFlexInt64(raw.TotalTx)
	if rewardSats <= 0 {
		return nil, "bad_response"
	}
	subSats := max(rewardSats-feeSats, 0)
	feeShare := float64(feeSats) / float64(rewardSats) * 100.0
	return &BtcRewardStats144{
		StartBlock:      raw.StartBlock,
		EndBlock:        raw.EndBlock,
		TotalRewardSats: rewardSats,
		TotalRewardBTC:  float64(rewardSats) / 1e8,
		TotalFeeSats:    feeSats,
		TotalFeeBTC:     float64(feeSats) / 1e8,
		SubsidySats:     subSats,
		SubsidyBTC:      float64(subSats) / 1e8,
		FeeSharePct:     feeShare,
		TotalTx:         txs,
	}, ""
}
