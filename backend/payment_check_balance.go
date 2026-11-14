package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

type payBalanceRow struct {
	Label       string    `json:"label"`
	Contract    string    `json:"contract"`
	Tier        tokenTier `json:"tier"`
	Finalized   string    `json:"finalized"`
	SafeDelta   string    `json:"safe_delta"`
	LatestDelta string    `json:"latest_delta"`
	Error       string    `json:"error,omitempty"`
}

func formatSignedUnits(d *big.Int, decimals int) string {
	if d == nil || d.Sign() == 0 {
		return "0"
	}
	if d.Sign() > 0 {
		return "+" + formatUnits(d, decimals)
	}
	return "-" + formatUnits(d, decimals)
}

func pad32EVMAddr(addr string) string {
	clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(addr)), "0x")
	if len(clean) >= 64 {
		return clean[len(clean)-64:]
	}
	return strings.Repeat("0", 64-len(clean)) + clean
}

func parseHexBigInt(s string) (*big.Int, bool) {
	raw := strings.TrimSpace(s)
	digits := strings.TrimPrefix(strings.TrimPrefix(raw, "0x"), "0X")
	if digits == "" || len(digits) == len(raw) {
		return nil, false
	}
	n, ok := new(big.Int).SetString(digits, 16)
	if !ok {
		return nil, false
	}
	return n, true
}

func evmBalanceRPCItem(id int, contract, addr, tag string) map[string]any {
	if contract == "" {
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "eth_getBalance",
			"params":  []any{addr, tag},
		}
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "eth_call",
		"params": []any{
			map[string]string{
				"to":   contract,
				"data": "0x70a08231" + pad32EVMAddr(addr),
			},
			tag,
		},
	}
}

func fetchEVMBalanceTagOnce(ctx context.Context, rpcURL, contract, addr, tag string) (*big.Int, string) {
	body, err := json.Marshal(evmBalanceRPCItem(1, contract, addr, tag))
	if err != nil {
		return nil, "bad_request"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rpcURL, bytes.NewReader(body))
	if err != nil {
		return nil, "bad_request"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", evmUserAgent)
	resp, err := riskHTTPClient.Do(req)
	if err != nil {
		return nil, upstreamErrCode(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, "rate_limited"
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Sprintf("upstream_http_%d", resp.StatusCode)
	}
	raw, err := readCapped(resp.Body, riskMaxBody)
	if err != nil {
		return nil, "bad_response"
	}
	var out struct {
		Result *string `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Error != nil || out.Result == nil {
		return nil, "bad_response"
	}
	n, ok := parseHexBigInt(*out.Result)
	if !ok {
		return nil, "bad_response"
	}
	return n, ""
}

// fetchEVMBalanceTripletOnce sends a single 3-item JSON-RPC batch
// ([latest, safe, finalized]) to rpcURL so all three block-tag reads are served
// in one round-trip on the same node. If rpcURL explicitly rejects JSON-RPC
// batch arrays (e.g. -32600 Invalid Request), it falls back to three tag calls
// pinned to that same rpcURL; any tag failure fails the entire triplet.
func fetchEVMBalanceTripletOnce(ctx context.Context, rpcURL, contract, addr string) ([3]*big.Int, string) {
	tags := [3]string{"latest", "safe", "finalized"}
	batchReq := []map[string]any{
		evmBalanceRPCItem(1, contract, addr, tags[0]),
		evmBalanceRPCItem(2, contract, addr, tags[1]),
		evmBalanceRPCItem(3, contract, addr, tags[2]),
	}
	body, err := json.Marshal(batchReq)
	if err != nil {
		return [3]*big.Int{}, "bad_request"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rpcURL, bytes.NewReader(body))
	if err != nil {
		return [3]*big.Int{}, "bad_request"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", evmUserAgent)
	resp, err := riskHTTPClient.Do(req)
	if err != nil {
		return [3]*big.Int{}, upstreamErrCode(err)
	}
	raw, readErr := readCapped(resp.Body, riskMaxBody)
	resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return [3]*big.Int{}, "rate_limited"
	}
	trimmed := bytes.TrimSpace(raw)
	batchRejected := (resp.StatusCode == http.StatusOK && (len(trimmed) == 0 || trimmed[0] != '[')) ||
		(resp.StatusCode == http.StatusBadRequest && (bytes.Contains(bytes.ToLower(trimmed), []byte("batch")) || bytes.Contains(trimmed, []byte("-32600"))))
	if batchRejected {
		var vals [3]*big.Int
		for i, tag := range tags {
			v, c := fetchEVMBalanceTagOnce(ctx, rpcURL, contract, addr, tag)
			if c != "" {
				return [3]*big.Int{}, c
			}
			vals[i] = v
		}
		return vals, ""
	}
	if resp.StatusCode != http.StatusOK {
		return [3]*big.Int{}, fmt.Sprintf("upstream_http_%d", resp.StatusCode)
	}
	if readErr != nil {
		return [3]*big.Int{}, "bad_response"
	}
	var batchResp []struct {
		ID     int     `json:"id"`
		Result *string `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &batchResp); err != nil || len(batchResp) != 3 {
		return [3]*big.Int{}, "bad_response"
	}
	var vals [3]*big.Int
	var seen [3]bool
	for _, item := range batchResp {
		if item.ID < 1 || item.ID > 3 || seen[item.ID-1] || item.Error != nil || item.Result == nil {
			return [3]*big.Int{}, "bad_response"
		}
		n, ok := parseHexBigInt(*item.Result)
		if !ok {
			return [3]*big.Int{}, "bad_response"
		}
		idx := item.ID - 1
		vals[idx] = n
		seen[idx] = true
	}
	if !seen[0] || !seen[1] || !seen[2] {
		return [3]*big.Int{}, "bad_response"
	}
	return vals, ""
}

func fetchEVMBalanceTripletWithFailover(ctx context.Context, rpcs []string, contract, addr string) ([3]*big.Int, string) {
	if len(rpcs) == 0 {
		return [3]*big.Int{}, "not_configured"
	}
	deadline := time.Now().Add(payUpstreamTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	lastCode := "unavailable"
	for i, u := range rpcs {
		rem := time.Until(deadline)
		if rem <= 0 {
			return [3]*big.Int{}, "timeout"
		}
		tryCtx, cancel := context.WithTimeout(ctx, rem/time.Duration(len(rpcs)-i))
		vals, code := fetchEVMBalanceTripletOnce(tryCtx, u, contract, addr)
		cancel()
		if code == "" {
			return vals, ""
		}
		lastCode = code
	}
	return [3]*big.Int{}, lastCode
}

// fetchEVMBalances queries finalized, safe, and latest balances for all
// registry contracts of asset on network (or native ETH when asset == "ETH").
// Each row sends one 3-tag JSON-RPC batch and fails over the entire triplet
// across rpcs so deltas are never computed across different RPC endpoints.
func fetchEVMBalances(ctx context.Context, rpcs []string, asset, network, addr string) []payBalanceRow {
	type targetSpec struct {
		label    string
		contract string
		tier     tokenTier
		decimals int
	}
	var specs []targetSpec
	if asset == "ETH" {
		specs = []targetSpec{{label: "ETH", contract: "", tier: tierNative, decimals: 18}}
	} else {
		for _, tok := range tokensFor(asset, network) {
			specs = append(specs, targetSpec{
				label:    tok.Label,
				contract: tok.Contract,
				tier:     tok.Tier,
				decimals: tok.Decimals,
			})
		}
	}
	if len(specs) == 0 {
		return nil
	}

	vals := make([][3]*big.Int, len(specs))
	codes := make([]string, len(specs))

	var g errgroup.Group
	g.SetLimit(4)
	for rowIdx, sp := range specs {
		rIdx := rowIdx
		contract := sp.contract
		g.Go(func() error {
			v, c := fetchEVMBalanceTripletWithFailover(ctx, rpcs, contract, addr)
			vals[rIdx] = v
			codes[rIdx] = c
			return nil
		})
	}
	_ = g.Wait()

	rows := make([]payBalanceRow, len(specs))
	for i, sp := range specs {
		row := payBalanceRow{
			Label:    sp.label,
			Contract: sp.contract,
			Tier:     sp.tier,
		}
		if codes[i] != "" {
			row.Error = codes[i]
			rows[i] = row
			continue
		}
		latVal, safeVal, finVal := vals[i][0], vals[i][1], vals[i][2]
		row.Finalized = formatUnits(finVal, sp.decimals)
		row.SafeDelta = formatSignedUnits(new(big.Int).Sub(safeVal, finVal), sp.decimals)
		row.LatestDelta = formatSignedUnits(new(big.Int).Sub(latVal, safeVal), sp.decimals)
		rows[i] = row
	}
	return rows
}

type tronPermKey struct {
	Address string `json:"address"`
	Weight  int64  `json:"weight"`
}

type tronPermission struct {
	PermissionName string        `json:"permission_name"`
	Threshold      int64         `json:"threshold"`
	Operations     string        `json:"operations"`
	Keys           []tronPermKey `json:"keys"`
}

// tronDangerousContractTypes lists TRON Transaction.Contract.ContractType IDs
// (from java-tron protocol/core/Tron.proto) whose execution can transfer value
// out of the account, lock/swap assets on-chain, burn issuance fees, or modify
// account permissions. Active permissions carry a 32-byte little-endian-bit
// operations bitmask (`operations[id/8] & (1 << (id%8))`); an active permission
// restricted exclusively to non-transfer operations (e.g. Stake 2.0
// FreezeBalanceV2=54, UnfreezeBalanceV2=55, DelegateResource=57,
// UnDelegateResource=58, VoteWitness=4) cannot move TRX/TRC-20 or change keys.
var tronDangerousContractTypes = []int{
	1,  // TransferContract (native TRX transfer)
	2,  // TransferAssetContract (TRC-10 transfer)
	5,  // WitnessCreateContract (burns 9,999 TRX SR application fee)
	6,  // AssetIssueContract (burns 1,024 TRX issue fee)
	9,  // ParticipateAssetIssueContract (sends TRX to token issuer)
	30, // CreateSmartContract (deploys contract + can transfer call_value TRX/TRC-10)
	31, // TriggerSmartContract (calls TRC-20 transfer/approve + can transfer call_value TRX)
	41, // ExchangeCreateContract (moves TRX/TRC-10 into DEX pool)
	42, // ExchangeInjectContract (moves TRX/TRC-10 into DEX pool)
	44, // ExchangeTransactionContract (swaps TRX/TRC-10)
	46, // AccountPermissionUpdateContract (updates owner/active permissions)
	51, // ShieldedTransferContract (shielded transfer)
	52, // MarketSellAssetContract (locks/sells TRX or TRC-10 on DEX order book)
}

// tronActiveOpsCanMoveFundsOrPerms reports whether a TRON active_permission
// operations hex bitmask authorizes any fund-moving or permission-changing
// ContractType. Empty or malformed hex fails closed (returns true).
func tronActiveOpsCanMoveFundsOrPerms(opsHex string) bool {
	s := strings.TrimSpace(opsHex)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if s == "" {
		return true
	}
	ops, err := hex.DecodeString(s)
	if err != nil || len(ops) == 0 {
		return true
	}
	for _, ct := range tronDangerousContractTypes {
		byteIdx := ct / 8
		bitIdx := uint(ct % 8)
		if byteIdx < len(ops) && (ops[byteIdx]&(1<<bitIdx)) != 0 {
			return true
		}
	}
	return false
}

type tronAccountPerms struct {
	Owner  *tronPermission  `json:"owner_permission"`
	Active []tronPermission `json:"active_permission"`
}

func normalizeTronPermKeyAddr(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if parsed, _, err := parseChainAddress("tron", s); err == nil {
		return parsed
	}
	if b58, err := tronHexToBase58(s); err == nil {
		return b58
	}
	return displayContractName(s)
}

func fetchTronAccountOnce(ctx context.Context, path, addr string) (*big.Int, tronAccountPerms, string) {
	payload, err := json.Marshal(map[string]any{
		"address": addr,
		"visible": true,
	})
	if err != nil {
		return nil, tronAccountPerms{}, "bad_request"
	}
	raw, code := tronGridDo(ctx, http.MethodPost, path, payload)
	if code != "" {
		return nil, tronAccountPerms{}, code
	}
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawObj); err != nil {
		return nil, tronAccountPerms{}, "bad_response"
	}
	if len(rawObj) == 0 {
		// Unactivated TRON account returns `{}`.
		return big.NewInt(0), tronAccountPerms{}, ""
	}
	var parsed struct {
		Address          string           `json:"address"`
		Balance          *int64           `json:"balance"`
		OwnerPermission  *tronPermission  `json:"owner_permission"`
		ActivePermission []tronPermission `json:"active_permission"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, tronAccountPerms{}, "bad_response"
	}
	perms := tronAccountPerms{
		Owner:  parsed.OwnerPermission,
		Active: parsed.ActivePermission,
	}
	if parsed.Balance == nil {
		if strings.TrimSpace(parsed.Address) == "" && parsed.OwnerPermission == nil && len(parsed.ActivePermission) == 0 {
			return nil, tronAccountPerms{}, "bad_response"
		}
		return big.NewInt(0), perms, ""
	}
	if *parsed.Balance < 0 {
		return nil, tronAccountPerms{}, "bad_response"
	}
	return big.NewInt(*parsed.Balance), perms, ""
}

func fetchTronAccountBalanceOnce(ctx context.Context, path, addr string) (*big.Int, string) {
	bal, _, code := fetchTronAccountOnce(ctx, path, addr)
	return bal, code
}

func fetchTronTRC20BalanceOnce(ctx context.Context, path, contract, addr, hex20 string) (*big.Int, string) {
	payload, err := json.Marshal(map[string]any{
		"owner_address":     addr,
		"contract_address":  contract,
		"function_selector": "balanceOf(address)",
		"parameter":         strings.Repeat("0", 24) + hex20,
		"visible":           true,
	})
	if err != nil {
		return nil, "bad_request"
	}
	raw, code := tronGridDo(ctx, http.MethodPost, path, payload)
	if code != "" {
		return nil, code
	}
	var parsed struct {
		Result struct {
			Result bool `json:"result"`
		} `json:"result"`
		ConstantResult []string `json:"constant_result"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || !parsed.Result.Result || len(parsed.ConstantResult) == 0 {
		return nil, "bad_response"
	}
	resHex := strings.TrimSpace(parsed.ConstantResult[0])
	if !strings.HasPrefix(strings.ToLower(resHex), "0x") {
		resHex = "0x" + resHex
	}
	n, ok := parseHexBigInt(resHex)
	if !ok {
		return nil, "bad_response"
	}
	return n, ""
}

// fetchTronBalances queries solidified and latest balances on TRON for TRX or
// registry TRC-20 contracts. SafeDelta is always "" on TRON.
func fetchTronBalances(ctx context.Context, asset, addr string) []payBalanceRow {
	rows, _, _ := fetchTronBalancesAndPerms(ctx, asset, addr)
	return rows
}

func fetchTronBalancesAndPerms(ctx context.Context, asset, addr string) ([]payBalanceRow, tronAccountPerms, string) {
	ctx, cancel := context.WithTimeout(ctx, payUpstreamTimeout)
	defer cancel()

	if asset == "TRX" {
		row := payBalanceRow{Label: "TRX", Contract: "", Tier: tierNative}
		var (
			latVal, solVal   *big.Int
			latPerms         tronAccountPerms
			latCode, solCode string
			wg               sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			latVal, latPerms, latCode = fetchTronAccountOnce(ctx, "/wallet/getaccount", addr)
		}()
		go func() {
			defer wg.Done()
			solVal, _, solCode = fetchTronAccountOnce(ctx, "/walletsolidity/getaccount", addr)
		}()
		wg.Wait()
		if latCode != "" {
			row.Error = latCode
			return []payBalanceRow{row}, tronAccountPerms{}, latCode
		}
		if solCode != "" {
			row.Error = solCode
			return []payBalanceRow{row}, latPerms, ""
		}
		row.Finalized = formatUnits(solVal, 6)
		row.SafeDelta = ""
		row.LatestDelta = formatSignedUnits(new(big.Int).Sub(latVal, solVal), 6)
		return []payBalanceRow{row}, latPerms, ""
	}

	toks := tokensFor(asset, "tron")
	if len(toks) == 0 {
		return nil, tronAccountPerms{}, ""
	}
	hex20, err := tronBase58ToHex(addr)
	if err != nil {
		rows := make([]payBalanceRow, len(toks))
		for i, tok := range toks {
			rows[i] = payBalanceRow{Label: tok.Label, Contract: tok.Contract, Tier: tok.Tier, Error: "bad_request"}
		}
		return rows, tronAccountPerms{}, ""
	}

	rows := make([]payBalanceRow, len(toks))
	for i, tok := range toks {
		row := payBalanceRow{Label: tok.Label, Contract: tok.Contract, Tier: tok.Tier}
		var (
			latVal, solVal   *big.Int
			latCode, solCode string
			wg               sync.WaitGroup
		)
		wg.Add(2)
		go func(contract string) {
			defer wg.Done()
			latVal, latCode = fetchTronTRC20BalanceOnce(ctx, "/wallet/triggerconstantcontract", contract, addr, hex20)
		}(tok.Contract)
		go func(contract string) {
			defer wg.Done()
			solVal, solCode = fetchTronTRC20BalanceOnce(ctx, "/walletsolidity/triggerconstantcontract", contract, addr, hex20)
		}(tok.Contract)
		wg.Wait()
		if latCode != "" {
			row.Error = latCode
			rows[i] = row
			continue
		}
		if solCode != "" {
			row.Error = solCode
			rows[i] = row
			continue
		}
		row.Finalized = formatUnits(solVal, tok.Decimals)
		row.SafeDelta = ""
		row.LatestDelta = formatSignedUnits(new(big.Int).Sub(latVal, solVal), tok.Decimals)
		rows[i] = row
	}
	return rows, tronAccountPerms{}, ""
}

const payBTCBalanceMaxPages = 4

type btcBalanceTx struct {
	TxID   string `json:"txid"`
	Status struct {
		Confirmed   bool   `json:"confirmed"`
		BlockHeight uint64 `json:"block_height"`
	} `json:"status"`
	Vin []struct {
		Prevout *struct {
			ScriptpubkeyAddress string `json:"scriptpubkey_address"`
			Value               int64  `json:"value"`
		} `json:"prevout"`
	} `json:"vin"`
	Vout []struct {
		ScriptpubkeyAddress string `json:"scriptpubkey_address"`
		Value               int64  `json:"value"`
	} `json:"vout"`
}

func btcTxNetForAddr(tx btcBalanceTx, addr string) int64 {
	var net int64
	for _, out := range tx.Vout {
		if out.ScriptpubkeyAddress == addr {
			net += out.Value
		}
	}
	for _, in := range tx.Vin {
		if in.Prevout != nil && in.Prevout.ScriptpubkeyAddress == addr {
			net -= in.Prevout.Value
		}
	}
	return net
}

// fetchBTCBalances computes finalized (>=6 conf), safe_delta (1-5 conf), and
// latest_delta (0 conf mempool) balances in BTC using Esplora address stats and
// recent chain transactions. All reads within an attempt are pinned to a single
// Esplora base URL so ChainStats and tx pages are never mixed across providers.
func fetchBTCBalances(ctx context.Context, addr string, heads payHeads) []payBalanceRow {
	ctx, cancel := context.WithTimeout(ctx, payUpstreamTimeout)
	defer cancel()

	row := payBalanceRow{Label: "BTC", Contract: "", Tier: tierNative}
	if heads.Finalized == 0 {
		row.Error = "unavailable"
		return []payBalanceRow{row}
	}

	bases := esploraAPIBases()
	if len(bases) == 0 {
		row.Error = "unavailable"
		return []payBalanceRow{row}
	}
	deadline, _ := ctx.Deadline()
	lastErr := "unavailable"
	for i, base := range bases {
		rem := time.Until(deadline)
		if rem <= 0 {
			row.Error = "timeout"
			return []payBalanceRow{row}
		}
		tryCtx, tryCancel := context.WithTimeout(ctx, rem/time.Duration(len(bases)-i))
		gotRow, errCode := fetchBTCBalancesAtBase(tryCtx, base, addr, heads)
		tryCancel()
		if errCode == "" {
			return []payBalanceRow{gotRow}
		}
		lastErr = errCode
		// "unavailable" here means deterministic >4-page unfinalized span or negative net, not an HTTP transport failure.
		if errCode == "unavailable" {
			break
		}
	}
	row.Error = lastErr
	return []payBalanceRow{row}
}

func fetchBTCBalancesAtBase(ctx context.Context, base, addr string, heads payHeads) (payBalanceRow, string) {
	row := payBalanceRow{Label: "BTC", Contract: "", Tier: tierNative}
	var (
		addrRaw, txsRaw   []byte
		addrCode, txsCode string
		wg                sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		addrRaw, addrCode = esploraGetAt(ctx, base, "/address/"+addr)
	}()
	go func() {
		defer wg.Done()
		txsRaw, txsCode = esploraGetAt(ctx, base, "/address/"+addr+"/txs")
	}()
	wg.Wait()

	if addrCode != "" {
		return row, addrCode
	}
	if txsCode != "" {
		return row, txsCode
	}

	var addrInfo struct {
		ChainStats struct {
			FundedTxoSum int64 `json:"funded_txo_sum"`
			SpentTxoSum  int64 `json:"spent_txo_sum"`
		} `json:"chain_stats"`
		MempoolStats struct {
			FundedTxoSum int64 `json:"funded_txo_sum"`
			SpentTxoSum  int64 `json:"spent_txo_sum"`
		} `json:"mempool_stats"`
	}
	if err := json.Unmarshal(addrRaw, &addrInfo); err != nil {
		return row, "bad_response"
	}

	var pageTxs []btcBalanceTx
	if err := json.Unmarshal(txsRaw, &pageTxs); err != nil {
		return row, "bad_response"
	}

	var pendingConfirmedSats int64
	crossedFinalized := false

	for page := 1; page <= payBTCBalanceMaxPages; page++ {
		var oldestConfirmedHeight uint64
		var lastTxID string
		hasConfirmed := false

		for _, tx := range pageTxs {
			if !tx.Status.Confirmed {
				continue
			}
			hasConfirmed = true
			oldestConfirmedHeight = tx.Status.BlockHeight
			lastTxID = tx.TxID
			if tx.Status.BlockHeight > heads.Finalized {
				pendingConfirmedSats += btcTxNetForAddr(tx, addr)
			}
		}

		if !hasConfirmed || oldestConfirmedHeight <= heads.Finalized {
			crossedFinalized = true
			break
		}
		if page == payBTCBalanceMaxPages || lastTxID == "" {
			break
		}

		nextRaw, nextCode := esploraGetAt(ctx, base, "/address/"+addr+"/txs/chain/"+lastTxID)
		if nextCode != "" {
			return row, nextCode
		}
		pageTxs = nil
		if err := json.Unmarshal(nextRaw, &pageTxs); err != nil {
			return row, "bad_response"
		}
	}

	confirmedNet := addrInfo.ChainStats.FundedTxoSum - addrInfo.ChainStats.SpentTxoSum
	mempoolNet := addrInfo.MempoolStats.FundedTxoSum - addrInfo.MempoolStats.SpentTxoSum
	finalizedSats := confirmedNet - pendingConfirmedSats

	if !crossedFinalized || finalizedSats < 0 {
		return row, "unavailable"
	}

	row.Finalized = formatUnits(big.NewInt(finalizedSats), 8)
	row.SafeDelta = formatSignedUnits(big.NewInt(pendingConfirmedSats), 8)
	row.LatestDelta = formatSignedUnits(big.NewInt(mempoolNet), 8)
	return row, ""
}

func fetchSolanaNativeBalanceOnce(ctx context.Context, rpcs []string, addr, commitment string) (*big.Int, string) {
	res, code := solanaRPCFailover(ctx, rpcs, "getBalance", addr, map[string]string{"commitment": commitment})
	if code != "" {
		return nil, code
	}
	var out struct {
		Value *uint64 `json:"value"`
	}
	if err := json.Unmarshal(res, &out); err != nil || out.Value == nil {
		return nil, "bad_response"
	}
	return new(big.Int).SetUint64(*out.Value), ""
}

type solanaATAAuth struct {
	Initialized     bool
	IsNonCanonical  bool
	Token           string
	Decimals        int
	ATA             string
	Owner           string
	Delegate        string
	DelegatedAmount *big.Int
	HasDelegatedAmt bool
}

// fetchSolanaMultiAccountSum sums SPL tokenAmount.amount across pubkeys at
// commitment using chunked getMultipleAccounts calls (<= 100 keys per call).
func fetchSolanaMultiAccountSum(ctx context.Context, rpcs, pubkeys []string, commitment string) (*big.Int, string) {
	total := big.NewInt(0)
	for start := 0; start < len(pubkeys); start += 100 {
		chunk := pubkeys[start:min(start+100, len(pubkeys))]
		res, code := solanaRPCFailover(ctx, rpcs, "getMultipleAccounts", chunk, map[string]any{
			"encoding":   "jsonParsed",
			"commitment": commitment,
		})
		if code != "" {
			return nil, code
		}
		var out struct {
			Value []*struct {
				Owner string          `json:"owner"`
				Data  json.RawMessage `json:"data"`
			} `json:"value"`
		}
		if err := json.Unmarshal(res, &out); err != nil || len(out.Value) != len(chunk) {
			return nil, "bad_response"
		}
		for _, v := range out.Value {
			if v == nil || v.Owner == solanaSystemProgramID {
				continue
			}
			var parsedData struct {
				Parsed struct {
					Info struct {
						TokenAmount struct {
							Amount string `json:"amount"`
						} `json:"tokenAmount"`
					} `json:"info"`
				} `json:"parsed"`
			}
			if err := json.Unmarshal(v.Data, &parsedData); err != nil {
				return nil, "bad_response"
			}
			n, ok := new(big.Int).SetString(strings.TrimSpace(parsedData.Parsed.Info.TokenAmount.Amount), 10)
			if !ok {
				return nil, "bad_response"
			}
			total.Add(total, n)
		}
	}
	return total, ""
}

func fetchSolanaSPLAccountOnce(ctx context.Context, rpcs []string, ata, commitment string) (*big.Int, solanaATAAuth, string) {
	res, code := solanaRPCFailover(ctx, rpcs, "getAccountInfo", ata, map[string]any{
		"encoding":   "jsonParsed",
		"commitment": commitment,
	})
	if code != "" {
		return nil, solanaATAAuth{}, code
	}
	var out struct {
		Value *struct {
			Owner string          `json:"owner"`
			Data  json.RawMessage `json:"data"`
		} `json:"value"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, solanaATAAuth{}, "bad_response"
	}
	if out.Value == nil {
		return big.NewInt(0), solanaATAAuth{}, ""
	}
	if out.Value.Owner == solanaSystemProgramID {
		var rawData []string
		if err := json.Unmarshal(out.Value.Data, &rawData); err == nil && len(rawData) >= 1 && rawData[0] == "" {
			return big.NewInt(0), solanaATAAuth{}, ""
		}
		return nil, solanaATAAuth{}, "bad_response"
	}
	// Note: closeAuthority is intentionally omitted — it can only close an empty
	// (0-balance) token account, never transfer or lock non-zero funds.
	var parsedData struct {
		Parsed struct {
			Info struct {
				Owner           string `json:"owner"`
				Delegate        string `json:"delegate"`
				DelegatedAmount *struct {
					Amount string `json:"amount"`
				} `json:"delegatedAmount"`
				TokenAmount struct {
					Amount string `json:"amount"`
				} `json:"tokenAmount"`
			} `json:"info"`
		} `json:"parsed"`
	}
	if err := json.Unmarshal(out.Value.Data, &parsedData); err != nil {
		return nil, solanaATAAuth{}, "bad_response"
	}
	n, ok := new(big.Int).SetString(strings.TrimSpace(parsedData.Parsed.Info.TokenAmount.Amount), 10)
	if !ok {
		return nil, solanaATAAuth{}, "bad_response"
	}
	auth := solanaATAAuth{
		Initialized: true,
		Owner:       displayContractName(parsedData.Parsed.Info.Owner),
		Delegate:    displayContractName(parsedData.Parsed.Info.Delegate),
	}
	if da := parsedData.Parsed.Info.DelegatedAmount; da != nil {
		auth.HasDelegatedAmt = true
		if dn, ok := new(big.Int).SetString(strings.TrimSpace(da.Amount), 10); ok {
			auth.DelegatedAmount = dn
		}
	}
	return n, auth, ""
}

func fetchSolanaSPLBalanceOnce(ctx context.Context, rpcs []string, ata, commitment string) (*big.Int, string) {
	val, _, code := fetchSolanaSPLAccountOnce(ctx, rpcs, ata, commitment)
	return val, code
}

// fetchSolanaBalances queries processed, confirmed, and finalized balances for
// native SOL or canonical ATA of registry SPL tokens (USDT, USDC).
func fetchSolanaBalances(ctx context.Context, rpcs []string, asset, addr string) []payBalanceRow {
	rows, _ := fetchSolanaBalancesAndAuth(ctx, rpcs, asset, addr)
	return rows
}

func fetchSolanaBalancesAndAuth(ctx context.Context, rpcs []string, asset, addr string) ([]payBalanceRow, []solanaATAAuth) {
	ctx, cancel := context.WithTimeout(ctx, payUpstreamTimeout)
	defer cancel()

	commitments := [3]string{"processed", "confirmed", "finalized"}

	if asset == "SOL" {
		row := payBalanceRow{Label: "SOL", Contract: "", Tier: tierNative}
		if len(rpcs) == 0 {
			row.Error = "not_configured"
			return []payBalanceRow{row}, nil
		}
		var vals [3]*big.Int
		var codes [3]string
		var wg sync.WaitGroup
		for i, c := range commitments {
			wg.Add(1)
			go func(i int, c string) {
				defer wg.Done()
				vals[i], codes[i] = fetchSolanaNativeBalanceOnce(ctx, rpcs, addr, c)
			}(i, c)
		}
		wg.Wait()
		for _, c := range codes {
			if c != "" {
				row.Error = c
				return []payBalanceRow{row}, nil
			}
		}
		procVal, confVal, finVal := vals[0], vals[1], vals[2]
		row.Finalized = formatUnits(finVal, 9)
		row.SafeDelta = formatSignedUnits(new(big.Int).Sub(confVal, finVal), 9)
		row.LatestDelta = formatSignedUnits(new(big.Int).Sub(procVal, confVal), 9)
		return []payBalanceRow{row}, nil
	}

	toks := tokensFor(asset, "sol")
	if len(toks) == 0 {
		return nil, nil
	}
	rows := make([]payBalanceRow, len(toks))
	var outAuths []solanaATAAuth
	for idx, tok := range toks {
		row := payBalanceRow{Label: tok.Label, Contract: tok.Contract, Tier: tok.Tier}
		if len(rpcs) == 0 {
			row.Error = "not_configured"
			rows[idx] = row
			continue
		}
		ata, err := deriveSolanaATA(addr, tok.Contract)
		if err != nil {
			row.Error = "bad_request"
			rows[idx] = row
			continue
		}
		var vals [3]*big.Int
		var auths [3]solanaATAAuth
		var codes [3]string
		var wg sync.WaitGroup
		for i, c := range commitments {
			wg.Add(1)
			go func(i int, c string) {
				defer wg.Done()
				vals[i], auths[i], codes[i] = fetchSolanaSPLAccountOnce(ctx, rpcs, ata, c)
			}(i, c)
		}
		wg.Wait()
		// Read ATA owner/delegate from confirmed commitment (or finalized if confirmed
		// errored), never from rollback-prone processed state.
		if codes[1] == "" {
			if auths[1].Initialized {
				a := auths[1]
				a.Token = tok.Label
				a.Decimals = tok.Decimals
				a.ATA = ata
				outAuths = append(outAuths, a)
			}
		} else if codes[2] == "" && auths[2].Initialized {
			a := auths[2]
			a.Token = tok.Label
			a.Decimals = tok.Decimals
			a.ATA = ata
			outAuths = append(outAuths, a)
		}
		var errCode string
		for _, c := range codes {
			if c != "" {
				errCode = c
				break
			}
		}
		if errCode != "" {
			row.Error = errCode
			rows[idx] = row
			continue
		}
		procVal, confVal, finVal := vals[0], vals[1], vals[2]
		row.Finalized = formatUnits(finVal, tok.Decimals)
		row.SafeDelta = formatSignedUnits(new(big.Int).Sub(confVal, finVal), tok.Decimals)
		row.LatestDelta = formatSignedUnits(new(big.Int).Sub(procVal, confVal), tok.Decimals)
		rows[idx] = row
	}
	return rows, outAuths
}
