package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	handlerTestEVMAddr  = "0x1111111111111111111111111111111111111111"
	handlerTestEVMPayer = "0x222200000000000000000000000000000000abcd"
	handlerTestEVMMimic = "0x222299999999999999999999999999999999abcd"
	handlerTestTronAddr = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
	handlerTestTronPay  = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
)

func newTestPaymentAPIHandler(t *testing.T, rpcs map[string][]string, blockscouts map[string]string) *APIHandler {
	t.Helper()
	origLim := tronGridLimiter
	tronGridLimiter = rateLimiterUnlimited()
	t.Cleanup(func() { tronGridLimiter = origLim })
	store := newTestRiskStore(t)
	svc := newAddressRiskService(store, rpcs["eth"])
	svc.chainRPCs = rpcs
	bsMap := map[string]string{"eth": "", "arb": "", "op": "", "base": ""}
	for k, v := range blockscouts {
		bsMap[k] = v
	}
	svc.blockscoutURLs = bsMap
	h := &APIHandler{
		cache: NewCache(10 * time.Minute),
		risk:  svc,
	}
	t.Cleanup(h.payBgWG.Wait)
	return h
}

func TestPaymentCheckValidation(t *testing.T) {
	h := newTestPaymentAPIHandler(t, nil, nil)

	cases := []struct {
		name       string
		method     string
		target     string
		wantStatus int
		wantSubstr string
	}{
		{
			name:       "USDC on tron rejected",
			method:     http.MethodGet,
			target:     "/api/opendata/crypto/payment-check/live?asset=USDC&network=tron&address=" + handlerTestTronAddr,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "unsupported asset/network",
		},
		{
			name:       "TRON address on eth rejected",
			method:     http.MethodGet,
			target:     "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address=" + handlerTestTronAddr,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "enter a 0x address (42 characters)",
		},
		{
			name:       "missing asset rejected",
			method:     http.MethodGet,
			target:     "/api/opendata/crypto/payment-check/history?network=eth&address=" + handlerTestEVMAddr,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "unsupported asset/network",
		},
		{
			name:       "POST rejected",
			method:     http.MethodPost,
			target:     "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address=" + handlerTestEVMAddr,
			wantStatus: http.StatusMethodNotAllowed,
			wantSubstr: "method not allowed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			rec := httptest.NewRecorder()
			if strings.Contains(tc.target, "/history") {
				h.PaymentCheckHistory(rec, req)
			} else {
				h.PaymentCheckLive(rec, req)
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantSubstr) {
				t.Fatalf("body = %q, want substring %q", rec.Body.String(), tc.wantSubstr)
			}
			if strings.Contains(rec.Body.String(), handlerTestTronAddr) || strings.Contains(rec.Body.String(), handlerTestEVMAddr) {
				t.Fatalf("error body must never echo user address: %q", rec.Body.String())
			}
		})
	}
}

func TestPaymentCheckLiveLatestSkipsDust(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			var tag string
			_ = json.Unmarshal(req.Params[0], &tag)
			switch tag {
			case "latest":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
			case "safe":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x5a","timestamp":"0x%x"}}`, nowSec-300)
			case "finalized":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x50","timestamp":"0x%x"}}`, nowSec-900)
			}
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			// Two incoming transfers: older 250 USDT from real payer at block 92, newer 0.05 USDT dust from lookalike at block 98
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[
				{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x000000000000000000000000000000000000000000000000000000000ee6b280",
					"blockNumber":"0x5c",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xreal100"
				},
				{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x000000000000000000000000000000000000000000000000000000000000c350",
					"blockNumber":"0x62",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xdust005"
				}
			]}`,
				erc20TransferTopic,
				"0x"+pad32EVMAddr(handlerTestEVMPayer),
				"0x"+pad32EVMAddr(handlerTestEVMAddr),
				nowSec-120,
				erc20TransferTopic,
				"0x"+pad32EVMAddr(handlerTestEVMMimic),
				"0x"+pad32EVMAddr(handlerTestEVMAddr),
				nowSec-10,
			)
		}
	}))
	defer rpcSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil)
	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Latest == nil {
		t.Fatalf("expected non-nil Latest")
	}
	if resp.Latest.TxHash != "0xreal100" || resp.Latest.Amount != "250" {
		t.Fatalf("Latest = %+v, want 0xreal100 (250 USDT, skipping dust)", resp.Latest)
	}
	foundPoisonAlert := false
	for _, a := range resp.Alerts {
		if a.Code == "poisoning_received" && a.TxHash == "0xdust005" {
			foundPoisonAlert = true
		}
	}
	if !foundPoisonAlert {
		t.Fatalf("Alerts = %+v, expected poisoning_received alert for 0xdust005", resp.Alerts)
	}
}

func TestPaymentCheckLiveOwnAddressFrozen(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			var callObj struct {
				Data string `json:"data"`
			}
			_ = json.Unmarshal(req.Params[0], &callObj)
			if strings.HasPrefix(strings.TrimPrefix(callObj.Data, "0x"), "e47d6060") {
				// Own address is frozen by USDT contract
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000001"}`)
				return
			}
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000005f5e100"}`)
		case "eth_getLogs":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[
				{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
					"blockNumber":"0x60",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xincoming1"
				}
			]}`,
				erc20TransferTopic,
				"0x"+pad32EVMAddr(handlerTestEVMPayer),
				"0x"+pad32EVMAddr(handlerTestEVMAddr),
				nowSec-30,
			)
		}
	}))
	defer rpcSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil)
	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Latest == nil || resp.Latest.TxHash != "0xincoming1" {
		t.Fatalf("Latest = %+v, want 0xincoming1 even when own address is frozen", resp.Latest)
	}
	foundFrozen := false
	for _, a := range resp.Alerts {
		if a.Severity == "critical" && a.Code == "own_address_frozen" {
			foundFrozen = true
		}
	}
	if !foundFrozen {
		t.Fatalf("Alerts = %+v, expected critical own_address_frozen alert", resp.Alerts)
	}
}

func TestPaymentCheckLiveBalanceErrorIsolated(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			var callObj struct {
				Data string `json:"data"`
			}
			_ = json.Unmarshal(req.Params[0], &callObj)
			if strings.HasPrefix(strings.TrimPrefix(callObj.Data, "0x"), "70a08231") {
				// Fail balanceOf calls
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[
				{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
					"blockNumber":"0x60",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xincoming2"
				}
			]}`,
				erc20TransferTopic,
				"0x"+pad32EVMAddr(handlerTestEVMPayer),
				"0x"+pad32EVMAddr(handlerTestEVMAddr),
				nowSec-20,
			)
		}
	}))
	defer rpcSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil)
	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.BalanceError == "" {
		t.Fatalf("expected non-empty BalanceError when balanceOf fails")
	}
	if resp.Heads.Latest != 100 {
		t.Fatalf("Heads.Latest = %d, want 100", resp.Heads.Latest)
	}
	if resp.Latest == nil || resp.Latest.TxHash != "0xincoming2" {
		t.Fatalf("Latest = %+v, want 0xincoming2", resp.Latest)
	}
}

func TestPaymentCheckHistoryNotCachedOnError(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
	}))
	defer rpcSrv.Close()

	var bsCalls atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)

	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bsCalls.Add(1)
		if shouldFail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		action := r.URL.Query().Get("action")
		if action == "tokentx" {
			fmt.Fprintf(w, `{"status":"1","message":"OK","result":[
				{
					"hash":"0xhist1",
					"from":%q,
					"to":%q,
					"value":"100000000",
					"timeStamp":"%d",
					"contractAddress":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"blockNumber":"90",
					"tokenSymbol":"USDT",
					"tokenDecimal":"6"
				}
			]}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-60)
			return
		}
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})

	// 1st call fails
	rec1 := httptest.NewRecorder()
	h.PaymentCheckHistory(rec1, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("1st status = %d", rec1.Code)
	}
	var resp1 payHistoryResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if len(resp1.Txs) != 0 {
		t.Fatalf("expected 0 txs on error, got %d", len(resp1.Txs))
	}

	// 2nd call succeeds because error was not cached
	shouldFail.Store(false)
	rec2 := httptest.NewRecorder()
	h.PaymentCheckHistory(rec2, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))
	var resp2 payHistoryResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if len(resp2.Txs) != 1 || resp2.Txs[0].TxHash != "0xhist1" {
		t.Fatalf("2nd response Txs = %+v, want [0xhist1]", resp2.Txs)
	}
}

func TestPaymentCheckLiveSeesNewTronIncomingDespiteHistoryCache(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	nowSec := nowMs / 1000

	// Subtest 1: TRON USDT
	t.Run("tron_usdt", func(t *testing.T) {
		var serveNewTx atomic.Bool
		tronSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/wallet/getnowblock":
				fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":1000,"timestamp":%d}}}`, nowMs)
			case r.URL.Path == "/walletsolidity/getnowblock":
				fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":980,"timestamp":%d}}}`, nowMs-60000)
			case r.URL.Path == "/wallet/triggerconstantcontract" || r.URL.Path == "/walletsolidity/triggerconstantcontract":
				fmt.Fprint(w, `{"result":{"result":true},"constant_result":["0000000000000000000000000000000000000000000000000000000000000000"]}`)
			case strings.HasSuffix(r.URL.Path, "/transactions/trc20"):
				if serveNewTx.Load() && r.URL.Query().Get("limit") == "20" {
					fmt.Fprintf(w, `{"data":[{
						"transaction_id":"tron_new_tx",
						"block_timestamp":%d,
						"from":%q,
						"to":%q,
						"type":"Transfer",
						"value":"50000000",
						"token_info":{"symbol":"USDT","address":"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t","decimals":6}
					}],"meta":{}}`, nowMs-3000, handlerTestTronPay, handlerTestTronAddr)
					return
				}
				fmt.Fprint(w, `{"data":[],"meta":{}}`)
			case strings.HasSuffix(r.URL.Path, "/transactions"):
				fmt.Fprint(w, `{"data":[],"meta":{}}`)
			case r.URL.Path == "/wallet/gettransactioninfobyid":
				fmt.Fprint(w, `{"blockNumber":998}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(tronSrv.Close)

		origTronURL := tronGridBaseURL
		tronGridBaseURL = tronSrv.URL
		t.Cleanup(func() { tronGridBaseURL = origTronURL })

		h := newTestPaymentAPIHandler(t, nil, nil)

		// 1st /live (history cache empty, recent empty)
		rec1 := httptest.NewRecorder()
		h.PaymentCheckLive(rec1, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=tron&address="+handlerTestTronAddr, nil))
		var resp1 payLiveResponse
		_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
		if resp1.Latest != nil {
			t.Fatalf("1st Latest = %+v, want nil", resp1.Latest)
		}

		// Also populate 60s history cache with empty history
		recHist := httptest.NewRecorder()
		h.PaymentCheckHistory(recHist, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=USDT&network=tron&address="+handlerTestTronAddr, nil))

		// Now recent endpoint returns a new incoming transfer within the 60s history cache TTL
		serveNewTx.Store(true)
		rec2 := httptest.NewRecorder()
		h.PaymentCheckLive(rec2, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=tron&address="+handlerTestTronAddr, nil))
		var resp2 payLiveResponse
		_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
		if resp2.Latest == nil || resp2.Latest.TxHash != "tron_new_tx" {
			t.Fatalf("2nd Latest = %+v, want tron_new_tx", resp2.Latest)
		}
	})

	// Subtest 2: EVM native ETH
	t.Run("evm_eth", func(t *testing.T) {
		rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "eth_getBlockByNumber":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
			case "eth_getBalance":
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0xde0b6b3a7640000"}`)
			}
		}))
		defer rpcSrv.Close()

		var serveNewETH atomic.Bool
		bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			action := r.URL.Query().Get("action")
			offset := r.URL.Query().Get("offset")
			if serveNewETH.Load() && action == "txlist" && offset == "20" {
				fmt.Fprintf(w, `{"status":"1","message":"OK","result":[{
					"hash":"0xeth_new_tx",
					"from":%q,
					"to":%q,
					"value":"1000000000000000000",
					"isError":"0",
					"timeStamp":"%d",
					"blockNumber":"99"
				}]}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-5)
				return
			}
			fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
		}))
		defer bsSrv.Close()

		h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})

		rec1 := httptest.NewRecorder()
		h.PaymentCheckLive(rec1, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=ETH&network=eth&address="+handlerTestEVMAddr, nil))
		var resp1 payLiveResponse
		_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
		if resp1.Latest != nil {
			t.Fatalf("1st ETH Latest = %+v, want nil", resp1.Latest)
		}

		// Populate 60s history cache
		recHist := httptest.NewRecorder()
		h.PaymentCheckHistory(recHist, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=ETH&network=eth&address="+handlerTestEVMAddr, nil))

		serveNewETH.Store(true)
		rec2 := httptest.NewRecorder()
		h.PaymentCheckLive(rec2, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=ETH&network=eth&address="+handlerTestEVMAddr, nil))
		var resp2 payLiveResponse
		_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
		if resp2.Latest == nil || resp2.Latest.TxHash != "0xeth_new_tx" {
			t.Fatalf("2nd ETH Latest = %+v, want 0xeth_new_tx", resp2.Latest)
		}
	})
}

func TestPaymentCheckLevelsRecomputedFromCache(t *testing.T) {
	nowSec := time.Now().Unix()
	var safeHex, finalizedHex atomic.Value
	safeHex.Store("0x5a")      // 90 initially
	finalizedHex.Store("0x50") // 80 initially

	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "eth_getBlockByNumber" {
			var tag string
			_ = json.Unmarshal(req.Params[0], &tag)
			switch tag {
			case "latest":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
			case "safe":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":%q,"timestamp":"0x%x"}}`, safeHex.Load().(string), nowSec-120)
			case "finalized":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":%q,"timestamp":"0x%x"}}`, finalizedHex.Load().(string), nowSec-600)
			}
		}
	}))
	defer rpcSrv.Close()

	var bsCalls atomic.Int32
	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bsCalls.Add(1)
		if r.URL.Query().Get("action") == "tokentx" {
			// Transfer at block 95 (0x5f)
			fmt.Fprintf(w, `{"status":"1","message":"OK","result":[{
				"hash":"0xrecomp",
				"from":%q,
				"to":%q,
				"value":"100000000",
				"timeStamp":"%d",
				"contractAddress":"0xdac17f958d2ee523a2206206994597c13d831ec7",
				"blockNumber":"95",
				"tokenSymbol":"USDT",
				"tokenDecimal":"6"
			}]}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-30)
			return
		}
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})

	// 1st /history: block 95 > safe (90) -> SOFT
	rec1 := httptest.NewRecorder()
	h.PaymentCheckHistory(rec1, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))
	var resp1 payHistoryResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if len(resp1.Txs) != 1 || resp1.Txs[0].Level != levelSoft {
		t.Fatalf("1st /history Txs = %+v, want level SOFT", resp1.Txs)
	}
	if bsCalls.Load() != 2 { // tokentx + txlist
		t.Fatalf("expected 2 Blockscout calls on cache miss, got %d", bsCalls.Load())
	}

	// Advance safe and finalized heads to 100 (0x64), >= block 95, and expire 4s heads cache
	safeHex.Store("0x64")
	finalizedHex.Store("0x64")
	h.cache.Delete("pay:heads:eth")

	// 2nd /history: hits 60s history cache (no new Blockscout calls!), but recomputes level as FINALIZED
	rec2 := httptest.NewRecorder()
	h.PaymentCheckHistory(rec2, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))
	var resp2 payHistoryResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if bsCalls.Load() != 2 {
		t.Fatalf("expected history cache hit (still 2 Blockscout calls), got %d", bsCalls.Load())
	}
	if len(resp2.Txs) != 1 || resp2.Txs[0].Level != levelFinalized || resp2.Txs[0].Progress != 100 {
		t.Fatalf("2nd /history Txs = %+v, want level FINALIZED (100%%)", resp2.Txs)
	}
}

func TestPaymentCheckLiveNeverFetchesHistory(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			var tag string
			_ = json.Unmarshal(req.Params[0], &tag)
			switch tag {
			case "latest":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
			case "safe":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x5a","timestamp":"0x%x"}}`, nowSec-540)
			case "finalized":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x50","timestamp":"0x%x"}}`, nowSec-960)
			}
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			// Return an unsettled log WITHOUT blockTimestamp (Timestamp == "") at block 99 (0x63 > safe)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[{
				"address":"0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9",
				"topics":[%q,%q,%q],
				"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
				"blockNumber":"0x63",
				"transactionHash":"0xarblog1"
			}]}`,
				erc20TransferTopic,
				"0x"+pad32EVMAddr(handlerTestEVMPayer),
				"0x"+pad32EVMAddr(handlerTestEVMAddr),
			)
		}
	}))
	defer rpcSrv.Close()

	var historyOffset1000Calls atomic.Int32
	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "1000" {
			historyOffset1000Calls.Add(1)
		}
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	}))
	defer bsSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"arb": {rpcSrv.URL}}, map[string]string{"arb": bsSrv.URL})

	start := time.Now()
	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=arb&address="+handlerTestEVMAddr, nil))
	elapsed := time.Since(start)

	if elapsed >= 1*time.Second {
		t.Fatalf("/live took %v, expected < 1s when Blockscout hangs", elapsed)
	}
	if got := historyOffset1000Calls.Load(); got != 0 {
		t.Fatalf("offset=1000 history calls = %d, want 0", got)
	}
	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Latest == nil || resp.Latest.TxHash != "0xarblog1" {
		t.Fatalf("Latest = %+v, want 0xarblog1", resp.Latest)
	}
	// Verify unknown timestamp (blockTime == 0) handling on unsettled log:
	if resp.Latest.Level != levelSoft || resp.Latest.Progress != 10 {
		t.Fatalf("Latest with unknown blockTime: level=%s progress=%d, want SOFT / 10", resp.Latest.Level, resp.Latest.Progress)
	}
}

func TestPaymentCheckAccessLogOmitsAddress(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))

	h := newTestPaymentAPIHandler(t, nil, nil)
	logMW := func(next http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(sw, r)
			logger.Info("request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", sw.status),
			)
		})
	}

	secretAddr := "0xdeadbeef1234567890abcdef1234567890abcdef"
	for _, path := range []string{
		"/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address=" + secretAddr,
		"/api/opendata/crypto/payment-check/history?asset=USDT&network=eth&address=" + secretAddr,
		"/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address=bad_" + secretAddr,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if strings.Contains(path, "/history") {
			logMW(h.PaymentCheckHistory).ServeHTTP(rec, req)
		} else {
			logMW(h.PaymentCheckLive).ServeHTTP(rec, req)
		}
	}

	logs := buf.String()
	if !strings.Contains(logs, "/api/opendata/crypto/payment-check/live") || !strings.Contains(logs, "/api/opendata/crypto/payment-check/history") {
		t.Fatalf("expected request paths in access log, got %s", logs)
	}
	if strings.Contains(strings.ToLower(logs), "deadbeef") {
		t.Fatalf("access log leaked queried address: %s", logs)
	}
}

func TestPaymentCheckHeadsUseLagSampler(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			var tag string
			_ = json.Unmarshal(req.Params[0], &tag)
			switch tag {
			case "latest":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
			case "safe":
				// Raw safeLag = 1000s
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x5a","timestamp":"0x%x"}}`, nowSec-1000)
			case "finalized":
				// Raw finalLag = 2000s
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x50","timestamp":"0x%x"}}`, nowSec-2000)
			}
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	defer rpcSrv.Close()

	// Seed the "base" sampler with two earlier samples (60s/900s and 80s/950s)
	// so the 3-sample median with (1000s/2000s) is 80s / 950s.
	origSampler := payLagSamplers["base"]
	s := &lagSampler{}
	now := time.Now()
	s.observe(now.Add(-2*time.Minute), 60, 900)
	s.observe(now.Add(-1*time.Minute), 80, 950)
	payLagSamplers["base"] = s
	defer func() { payLagSamplers["base"] = origSampler }()

	h := newTestPaymentAPIHandler(t, map[string][]string{"base": {rpcSrv.URL}}, nil)
	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDC&network=base&address="+handlerTestEVMAddr, nil))

	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Heads.SafeLagSec != 80 || resp.Heads.FinalLagSec != 950 {
		t.Fatalf("Heads lag = (%d, %d), want sampler median (80, 950)", resp.Heads.SafeLagSec, resp.Heads.FinalLagSec)
	}
}

func TestPaymentCheckLocalErrorFixedCodeAndLiveMarksError(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[
				{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
					"blockNumber":"0x60",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xincoming_local_err"
				}
			]}`,
				erc20TransferTopic,
				"0x"+pad32EVMAddr(handlerTestEVMPayer),
				"0x"+pad32EVMAddr(handlerTestEVMAddr),
				nowSec-20,
			)
		}
	}))
	defer rpcSrv.Close()

	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") == "tokentx" {
			fmt.Fprintf(w, `{"status":"1","message":"OK","result":[{
				"hash":"0xincoming_local_err",
				"from":%q,
				"to":%q,
				"value":"100000000",
				"timeStamp":"%d",
				"contractAddress":"0xdac17f958d2ee523a2206206994597c13d831ec7",
				"blockNumber":"96",
				"tokenSymbol":"USDT",
				"tokenDecimal":"6"
			}]}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-20)
			return
		}
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})
	// Drop stablecoin_events so store.listHits(ownAddr) succeeds on address_risk_hits,
	// while applyLocalHits -> store.riskPoolForAddresses fails with a raw SQLite error.
	if _, err := h.risk.store.db.Exec(`DROP TABLE stablecoin_events`); err != nil {
		t.Fatalf("drop table: %v", err)
	}

	// 1. /history must report local source status="error" with fixed error="unavailable" (never raw SQLite text)
	recHist := httptest.NewRecorder()
	h.PaymentCheckHistory(recHist, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))
	var histResp payHistoryResponse
	if err := json.Unmarshal(recHist.Body.Bytes(), &histResp); err != nil {
		t.Fatalf("unmarshal history: %v", err)
	}
	var histLocal *riskSource
	for i := range histResp.Sources {
		if histResp.Sources[i].ID == "local" {
			histLocal = &histResp.Sources[i]
		}
	}
	if histLocal == nil || histLocal.Status != "error" || histLocal.Error != "unavailable" {
		t.Fatalf("/history local source = %+v, want status=error error=unavailable", histLocal)
	}

	// 2. /live must also mark local source status="error" error="unavailable" when applyLocalHits fails
	recLive := httptest.NewRecorder()
	h.PaymentCheckLive(recLive, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))
	var liveResp payLiveResponse
	if err := json.Unmarshal(recLive.Body.Bytes(), &liveResp); err != nil {
		t.Fatalf("unmarshal live: %v", err)
	}
	var liveLocal *riskSource
	for i := range liveResp.Sources {
		if liveResp.Sources[i].ID == "local" {
			liveLocal = &liveResp.Sources[i]
		}
	}
	if liveLocal == nil || liveLocal.Status != "error" || liveLocal.Error != "unavailable" {
		t.Fatalf("/live local source = %+v, want status=error error=unavailable", liveLocal)
	}
}

func TestPaymentCheckLiveOneUSDTLookalikeAlert(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			// 1st log at block 95: 100 USDT from real counterparty
			// 2nd log at block 96: 1 USDT (non-dust!) from lookalike counterparty (G1)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[
				{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
					"blockNumber":"0x5f",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xreal100"
				},
				{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x00000000000000000000000000000000000000000000000000000000000f4240",
					"blockNumber":"0x60",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xlookalike1usdt"
				}
			]}`,
				erc20TransferTopic,
				"0x"+pad32EVMAddr(handlerTestEVMPayer),
				"0x"+pad32EVMAddr(handlerTestEVMAddr),
				nowSec-120,
				erc20TransferTopic,
				"0x"+pad32EVMAddr(handlerTestEVMMimic),
				"0x"+pad32EVMAddr(handlerTestEVMAddr),
				nowSec-30,
			)
		}
	}))
	defer rpcSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, nil)
	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))

	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// Settlement card selection rule is unchanged: 1 USDT is non-dust so Latest is 0xlookalike1usdt
	if resp.Latest == nil || resp.Latest.TxHash != "0xlookalike1usdt" {
		t.Fatalf("Latest = %+v, want 0xlookalike1usdt", resp.Latest)
	}
	foundAlert := false
	for _, a := range resp.Alerts {
		if a.Severity == "warning" && a.Code == "poisoning_received" && a.TxHash == "0xlookalike1usdt" {
			foundAlert = true
		}
	}
	if !foundAlert {
		t.Fatalf("Alerts = %+v, expected warning poisoning_received for 1 USDT lookalike transfer", resp.Alerts)
	}
}

func TestPaymentCheckLiveSentToLookalikeAlert(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	defer rpcSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, nil)
	// Seed history cache with:
	// 1. Earlier incoming from real counterparty (block 90)
	// 2. Recent outgoing of 500 USDT to lookalike counterparty (block 95, within 24h)
	histKey := "pay:hist:eth:USDT:" + handlerTestEVMAddr
	h.cache.SetWithTTL(histKey, &cachedPayHistory{
		txs: []payTx{
			{
				TxHash:        "0xsent_wrong",
				Direction:     "out",
				Timestamp:     time.Unix(nowSec-60, 0).UTC().Format(time.RFC3339),
				Amount:        "500",
				Symbol:        "USDT",
				TokenContract: "0xdac17f958d2ee523a2206206994597c13d831ec7",
				TokenTier:     tierNative,
				Counterparty:  handlerTestEVMMimic,
				Block:         95,
				rawValue:      "500000000",
			},
			{
				TxHash:        "0xreal_in",
				Direction:     "in",
				Timestamp:     time.Unix(nowSec-3600, 0).UTC().Format(time.RFC3339),
				Amount:        "500",
				Symbol:        "USDT",
				TokenContract: "0xdac17f958d2ee523a2206206994597c13d831ec7",
				TokenTier:     tierNative,
				Counterparty:  handlerTestEVMPayer,
				Block:         90,
				rawValue:      "500000000",
			},
		},
	}, payHistoryCacheTTL)

	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))

	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	foundSentAlert := false
	for _, a := range resp.Alerts {
		if a.Severity == "critical" && a.Code == "sent_to_lookalike" && a.TxHash == "0xsent_wrong" {
			foundSentAlert = true
		}
	}
	if !foundSentAlert {
		t.Fatalf("Alerts = %+v, expected critical sent_to_lookalike alert for 0xsent_wrong", resp.Alerts)
	}
}

func TestPaymentCheckLiveDedupesAlertPerTxHash(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	defer rpcSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, nil)
	// Seed history cache with:
	// 1. Earlier incoming from real counterparty (block 90)
	// 2. Counterfeit USDT transfer from lookalike counterparty (block 95, within 24h)
	//    -> carries BOTH counterfeit_token and lookalike flags on the same tx_hash.
	histKey := "pay:hist:eth:USDT:" + handlerTestEVMAddr
	h.cache.SetWithTTL(histKey, &cachedPayHistory{
		txs: []payTx{
			{
				TxHash:        "0xfake_and_lookalike",
				Direction:     "in",
				Timestamp:     time.Unix(nowSec-60, 0).UTC().Format(time.RFC3339),
				Amount:        "1000",
				Symbol:        "USDT",
				TokenContract: "0x1111111111111111111111111111111111111111",
				TokenTier:     tierCounterfeit,
				Counterparty:  handlerTestEVMMimic,
				Block:         95,
				rawValue:      "1000000000",
			},
			{
				TxHash:        "0xreal_in",
				Direction:     "in",
				Timestamp:     time.Unix(nowSec-3600, 0).UTC().Format(time.RFC3339),
				Amount:        "500",
				Symbol:        "USDT",
				TokenContract: "0xdac17f958d2ee523a2206206994597c13d831ec7",
				TokenTier:     tierNative,
				Counterparty:  handlerTestEVMPayer,
				Block:         90,
				rawValue:      "500000000",
			},
		},
	}, payHistoryCacheTTL)

	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))

	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var matching []payAlert
	for _, a := range resp.Alerts {
		if a.TxHash == "0xfake_and_lookalike" {
			matching = append(matching, a)
		}
	}
	if len(matching) != 1 || matching[0].Code != "counterfeit_received" || matching[0].Severity != "critical" {
		t.Fatalf("Alerts for 0xfake_and_lookalike = %+v, want exactly 1 critical counterfeit_received alert", matching)
	}
}

func TestLiveAlertForLookalikeKnown(t *testing.T) {
	nowSec := time.Now().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	defer rpcSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, nil)
	const knownPoisoner = "0xdead00000000000000000000000000000000beef"
	if err := h.risk.store.upsertLookalikes(context.Background(), "eth", []lookalikeRow{{
		Lookalike: knownPoisoner,
		Imitated:  handlerTestEVMPayer,
		Hits:      10,
		Victims:   5,
	}}, "2026-10-06"); err != nil {
		t.Fatalf("upsertLookalikes: %v", err)
	}

	// Seed history cache with:
	// 1. Incoming 0-value transfer from knownPoisoner (no prior real counterparty in cache!) -> poisoning_received (warning)
	// 2. Real outgoing transfer to knownPoisoner -> sent_to_lookalike (critical)
	histKey := "pay:hist:eth:USDT:" + handlerTestEVMAddr
	h.cache.SetWithTTL(histKey, &cachedPayHistory{
		txs: []payTx{
			{
				TxHash:        "0xknown_poison_out",
				Direction:     "out",
				Timestamp:     time.Unix(nowSec-30, 0).UTC().Format(time.RFC3339),
				Amount:        "200",
				Symbol:        "USDT",
				TokenContract: "0xdac17f958d2ee523a2206206994597c13d831ec7",
				TokenTier:     tierNative,
				Counterparty:  knownPoisoner,
				Block:         96,
				rawValue:      "200000000",
			},
			{
				TxHash:        "0xknown_poison_in",
				Direction:     "in",
				Timestamp:     time.Unix(nowSec-60, 0).UTC().Format(time.RFC3339),
				Amount:        "0",
				Symbol:        "USDT",
				TokenContract: "0xdac17f958d2ee523a2206206994597c13d831ec7",
				TokenTier:     tierNative,
				Counterparty:  knownPoisoner,
				Block:         95,
				rawValue:      "0",
			},
		},
	}, payHistoryCacheTTL)

	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+handlerTestEVMAddr, nil))

	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var gotIn, gotOut bool
	for _, a := range resp.Alerts {
		if a.TxHash == "0xknown_poison_in" && a.Code == "poisoning_received" && a.Severity == "warning" {
			gotIn = true
		}
		if a.TxHash == "0xknown_poison_out" && a.Code == "sent_to_lookalike" && a.Severity == "critical" {
			gotOut = true
		}
	}
	if !gotIn || !gotOut {
		t.Fatalf("Alerts = %+v, want poisoning_received (warning) on 0xknown_poison_in and sent_to_lookalike (critical) on 0xknown_poison_out", resp.Alerts)
	}
}

func TestHandlePaymentCheckLiveAndHistoryBTCAndSolana(t *testing.T) {
	const (
		btcSelf   = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
		btcSender = "bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh"
		solSelf   = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		solSender = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	)
	nowSec := time.Now().Unix()

	origMempool, origDefault := mempoolBaseURL, defaultMempoolURLForFailover
	t.Cleanup(func() {
		mempoolBaseURL = origMempool
		defaultMempoolURLForFailover = origDefault
	})

	// Mock Esplora server as BOTH mempoolBaseURL and defaultMempoolURLForFailover so default failover host list is active!
	btcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/blocks":
			w.Write([]byte(`[
				{"height":970600,"timestamp":` + fmt.Sprintf("%d", nowSec) + `},
				{"height":970599,"timestamp":` + fmt.Sprintf("%d", nowSec-600) + `},
				{"height":970598,"timestamp":` + fmt.Sprintf("%d", nowSec-1200) + `},
				{"height":970597,"timestamp":` + fmt.Sprintf("%d", nowSec-1800) + `},
				{"height":970596,"timestamp":` + fmt.Sprintf("%d", nowSec-2400) + `},
				{"height":970595,"timestamp":` + fmt.Sprintf("%d", nowSec-3000) + `}
			]`))
		case "/api/address/" + btcSelf:
			w.Write([]byte(`{
				"chain_stats":{"funded_txo_sum":100000000,"spent_txo_sum":0},
				"mempool_stats":{"funded_txo_sum":25000000,"spent_txo_sum":0}
			}`))
		case "/api/address/" + btcSelf + "/txs":
			// 0-conf incoming with RBF + 6-conf incoming
			w.Write([]byte(`[
				{"txid":"tx_0conf","status":{"confirmed":false},"vin":[{"sequence":4294967293,"prevout":{"scriptpubkey_address":"` + btcSender + `","value":25000000}}],"vout":[{"scriptpubkey_address":"` + btcSelf + `","value":25000000}]},
				{"txid":"tx_6conf","status":{"confirmed":true,"block_height":970595,"block_time":` + fmt.Sprintf("%d", nowSec-3000) + `},"vin":[{"sequence":4294967295,"prevout":{"scriptpubkey_address":"` + btcSender + `","value":100000000}}],"vout":[{"scriptpubkey_address":"` + btcSelf + `","value":100000000}]}
			]`))
		default:
			w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(btcSrv.Close)
	mempoolBaseURL = btcSrv.URL
	defaultMempoolURLForFailover = btcSrv.URL

	// Mock Solana JSON-RPC server serving SOL + frozen USDC ATA + recent system transfer
	solSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "getSlot":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":454805000}`))
		case "getBlockTime":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + fmt.Sprintf("%d", nowSec) + `}`))
		case "getBalance":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":2000000000}}`))
		case "getAccountInfo":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":{"data":{"parsed":{"info":{"tokenAmount":{"amount":"50000000","decimals":6}}}}}}}`))
		case "getMultipleAccounts":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":[{"data":{"parsed":{"info":{"state":"frozen"}}}}]}}`))
		case "getSignaturesForAddress":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"signature":"sol_sig_1","slot":454804999,"blockTime":` + fmt.Sprintf("%d", nowSec-10) + `,"err":null}]}`))
		case "getTransaction":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
				"slot":454804999,
				"blockTime":` + fmt.Sprintf("%d", nowSec-10) + `,
				"transaction":{"message":{
					"accountKeys":["` + solSender + `","` + solSelf + `","` + solanaSystemProgramID + `"],
					"instructions":[{"program":"system","parsed":{"type":"transfer","info":{"source":"` + solSender + `","destination":"` + solSelf + `","lamports":2000000000}}}]
				}},
				"meta":{"err":null}
			}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer solSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"sol": {solSrv.URL}}, nil)

	// 1. BTC /live: Latest selects unconfirmed 0-conf incoming (DANGER, rbf_signaled), Balance = Finalized 1, SafeDelta 0, LatestDelta +0.25
	recBTCLive := httptest.NewRecorder()
	h.PaymentCheckLive(recBTCLive, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=BTC&network=btc&address="+btcSelf, nil))
	if recBTCLive.Code != http.StatusOK {
		t.Fatalf("BTC /live code = %d, body = %s", recBTCLive.Code, recBTCLive.Body.String())
	}
	var btcLive payLiveResponse
	if err := json.Unmarshal(recBTCLive.Body.Bytes(), &btcLive); err != nil {
		t.Fatalf("unmarshal BTC /live: %v", err)
	}
	if btcLive.Latest == nil || btcLive.Latest.TxHash != "tx_0conf" || btcLive.Latest.Level != levelDanger || btcLive.Latest.TokenTier != tierNative {
		t.Fatalf("BTC Latest = %+v, want tx_0conf DANGER tierNative (S5)", btcLive.Latest)
	}

	// 2. BTC /history on default mempool URL: Scope.Hosts and Sources[0].Hosts must BOTH include blockstream.info!
	recBTCHist := httptest.NewRecorder()
	h.PaymentCheckHistory(recBTCHist, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=BTC&network=btc&address="+btcSelf, nil))
	if recBTCHist.Code != http.StatusOK {
		t.Fatalf("BTC /history code = %d, body = %s", recBTCHist.Code, recBTCHist.Body.String())
	}
	var btcHist payHistoryResponse
	if err := json.Unmarshal(recBTCHist.Body.Bytes(), &btcHist); err != nil {
		t.Fatalf("unmarshal BTC /history: %v", err)
	}
	hasBlockstream := false
	for _, host := range btcHist.Scope.Hosts {
		if host == "blockstream.info" {
			hasBlockstream = true
		}
	}
	if !hasBlockstream {
		t.Fatalf("BTC /history Scope.Hosts = %v, want blockstream.info included on default mempool config", btcHist.Scope.Hosts)
	}

	// 3. Solana SOL /live: Latest selects native SOL transfer (SAFE)
	recSOLLive := httptest.NewRecorder()
	h.PaymentCheckLive(recSOLLive, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=SOL&network=sol&address="+solSelf, nil))
	if recSOLLive.Code != http.StatusOK {
		t.Fatalf("SOL /live code = %d, body = %s", recSOLLive.Code, recSOLLive.Body.String())
	}
	var solLive payLiveResponse
	if err := json.Unmarshal(recSOLLive.Body.Bytes(), &solLive); err != nil {
		t.Fatalf("unmarshal SOL /live: %v", err)
	}
	if solLive.Latest == nil || solLive.Latest.TxHash != "sol_sig_1" || solLive.Latest.Amount != "2" || solLive.Latest.TokenTier != tierNative {
		t.Fatalf("SOL Latest = %+v, want sol_sig_1 (2 SOL native)", solLive.Latest)
	}

	// 4. Solana USDC /live: frozen ATA triggers critical own_address_frozen alert!
	recUSDCLive := httptest.NewRecorder()
	h.PaymentCheckLive(recUSDCLive, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDC&network=sol&address="+solSelf, nil))
	if recUSDCLive.Code != http.StatusOK {
		t.Fatalf("Solana USDC /live code = %d, body = %s", recUSDCLive.Code, recUSDCLive.Body.String())
	}
	var usdcLive payLiveResponse
	if err := json.Unmarshal(recUSDCLive.Body.Bytes(), &usdcLive); err != nil {
		t.Fatalf("unmarshal Solana USDC /live: %v", err)
	}
	foundFrozen := false
	for _, a := range usdcLive.Alerts {
		if a.Code == "own_address_frozen" && a.Severity == "critical" {
			foundFrozen = true
		}
	}
	if !foundFrozen {
		t.Fatalf("Solana USDC Alerts = %+v, expected critical own_address_frozen alert", usdcLive.Alerts)
	}
	// EIP-7702 is EVM-only: no eip7702 source on Bitcoin or Solana.
	for _, resp := range []payLiveResponse{btcLive, solLive, usdcLive} {
		for _, s := range resp.Sources {
			if s.ID == "eip7702" {
				t.Errorf("%s /live lists %+v", resp.Network, s)
			}
		}
	}
}

// fakeEVMLiveRPC answers the /live EVM calls (heads, balances, freeze checks,
// unsettled logs) with neutral values and eth_getCode with code; it counts
// eth_getCode calls. status != 0 fails eth_getCode with that HTTP status.
func fakeEVMLiveRPC(t *testing.T, code string, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	nowSec := time.Now().Unix()
	var getCode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_getCode":
			getCode.Add(1)
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%q}`, code)
		case "eth_call", "eth_getBalance":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &getCode
}

func payLive(t *testing.T, h *APIHandler, query string) payLiveResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	h.PaymentCheckLive(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?"+query, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp payLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return resp
}

func TestPaymentCheckLiveOwnAddressEIP7702(t *testing.T) {
	rpc, getCode := fakeEVMLiveRPC(t, eip7702TestCode, 0)
	h := newTestPaymentAPIHandler(t, map[string][]string{"base": {rpc.URL}}, nil)
	q := "asset=USDC&network=base&address=" + handlerTestEVMAddr

	resp := payLive(t, h, q)
	var got *payAlert
	for i := range resp.Alerts {
		if resp.Alerts[i].Code == "own_address_eip7702" {
			got = &resp.Alerts[i]
		}
	}
	if got == nil {
		t.Fatalf("Alerts = %+v, want an own_address_eip7702 alert", resp.Alerts)
	}
	want := "Your receiving address has an active EIP-7702 delegation to " + eip7702TestDelegate +
		" — code at that contract can move incoming funds."
	if got.Severity != "warning" || got.Message != want || got.Address != eip7702TestDelegate {
		t.Errorf("alert = %+v, want warning %q with address %s", *got, want, eip7702TestDelegate)
	}

	// Like the issuer-freeze check, the own-address code check is listed in
	// the sources (same RPC hosts), so a failure is visible.
	if src := payLiveSource(t, resp, "eip7702"); src.Status != "ok" || strings.Join(src.Hosts, ",") != strings.Join(hostsOf(rpc.URL), ",") {
		t.Errorf("eip7702 source = %+v, want ok on the RPC hosts", src)
	}

	// Polled every few seconds: the delegation state is cached briefly.
	payLive(t, h, q)
	if getCode.Load() != 1 {
		t.Errorf("eth_getCode calls = %d after two polls, want 1 (cached)", getCode.Load())
	}
}

func payLiveSource(t *testing.T, resp payLiveResponse, id string) riskSource {
	t.Helper()
	for _, s := range resp.Sources {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("source %q missing from %+v", id, resp.Sources)
	return riskSource{}
}

func TestPaymentCheckLiveEIP7702NoAlertForEOAOrFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		code      string
		status    int
		srcStatus string
		srcError  string
		calls     int32 // eth_getCode calls after two polls
	}{
		"plain EOA":      {code: "0x", srcStatus: "ok", calls: 1},
		"contract":       {code: "0x6080604052", srcStatus: "ok", calls: 1},
		"getCode failed": {status: http.StatusBadGateway, srcStatus: "error", srcError: "upstream_http_502", calls: 2},
	} {
		t.Run(name, func(t *testing.T) {
			rpc, getCode := fakeEVMLiveRPC(t, tc.code, tc.status)
			h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpc.URL}}, nil)
			q := "asset=USDT&network=eth&address=" + handlerTestEVMAddr
			resp := payLive(t, h, q)
			for _, a := range resp.Alerts {
				if a.Code == "own_address_eip7702" {
					t.Errorf("unexpected alert %+v", a)
				}
			}
			if src := payLiveSource(t, resp, "eip7702"); src.Status != tc.srcStatus || src.Error != tc.srcError {
				t.Errorf("eip7702 source = %+v, want status %q error %q", src, tc.srcStatus, tc.srcError)
			}
			payLive(t, h, q) // a failed check is not cached: the next poll retries
			if getCode.Load() != tc.calls {
				t.Errorf("eth_getCode calls = %d after two polls, want %d", getCode.Load(), tc.calls)
			}
		})
	}
}

func TestPaymentCheckLiveInvalidatesStaleHistoryCacheOnNewTx(t *testing.T) {
	nowSec := time.Now().Unix()
	var serveNewTx atomic.Bool

	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			var tag string
			_ = json.Unmarshal(req.Params[0], &tag)
			switch tag {
			case "latest":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
			case "safe":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x5a","timestamp":"0x%x"}}`, nowSec-120)
			case "finalized":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x50","timestamp":"0x%x"}}`, nowSec-600)
			}
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			if serveNewTx.Load() {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
					"blockNumber":"0x63",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xnew_arrival"
				}]}`,
					erc20TransferTopic,
					"0x"+pad32EVMAddr(handlerTestEVMPayer),
					"0x"+pad32EVMAddr(handlerTestEVMAddr),
					nowSec-5,
				)
				return
			}
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	defer rpcSrv.Close()

	var bsTokCalls atomic.Int32
	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") == "tokentx" {
			bsTokCalls.Add(1)
			if serveNewTx.Load() {
				fmt.Fprintf(w, `{"status":"1","message":"OK","result":[{
					"hash":"0xnew_arrival",
					"from":%q,
					"to":%q,
					"value":"100000000",
					"timeStamp":"%d",
					"contractAddress":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"blockNumber":"99",
					"tokenSymbol":"USDT",
					"tokenDecimal":"6"
				}]}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-5)
				return
			}
		}
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})
	q := "asset=USDT&network=eth&address=" + handlerTestEVMAddr

	// 1. Initial /history warms 60s pay:hist cache with empty txs.
	recH1 := httptest.NewRecorder()
	h.PaymentCheckHistory(recH1, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))
	var h1 payHistoryResponse
	if err := json.Unmarshal(recH1.Body.Bytes(), &h1); err != nil {
		t.Fatalf("unmarshal h1: %v", err)
	}
	if len(h1.Txs) != 0 || bsTokCalls.Load() != 1 {
		t.Fatalf("initial history len=%d bsTokCalls=%d, want 0, 1", len(h1.Txs), bsTokCalls.Load())
	}

	// 2. New transfer arrives within 60s TTL; /live sees 0xnew_arrival and must invalidate pay:hist.
	serveNewTx.Store(true)
	liveResp := payLive(t, h, q)
	if liveResp.Latest == nil || liveResp.Latest.TxHash != "0xnew_arrival" {
		t.Fatalf("live Latest = %+v, want 0xnew_arrival", liveResp.Latest)
	}

	// 3. Immediate follow-up /history (triggered by frontend seeing nextHash != prevHash)
	// must NOT serve the stale 60s empty cache.
	recH2 := httptest.NewRecorder()
	h.PaymentCheckHistory(recH2, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))
	var h2 payHistoryResponse
	if err := json.Unmarshal(recH2.Body.Bytes(), &h2); err != nil {
		t.Fatalf("unmarshal h2: %v", err)
	}
	if len(h2.Txs) != 1 || h2.Txs[0].TxHash != "0xnew_arrival" {
		t.Fatalf("follow-up history Txs = %+v, want [0xnew_arrival] instead of stale 60s cache", h2.Txs)
	}

	// 4. Subsequent /live + /history when 0xnew_arrival is ALREADY in pay:hist must keep the cache intact.
	callsAfterRefill := bsTokCalls.Load()
	_ = payLive(t, h, q)
	recH3 := httptest.NewRecorder()
	h.PaymentCheckHistory(recH3, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))
	if bsTokCalls.Load() != callsAfterRefill {
		t.Fatalf("expected pay:hist cache hit when latest tx is already in history; bsTokCalls went %d -> %d", callsAfterRefill, bsTokCalls.Load())
	}
}

func TestPaymentCheckLiveTruncatedHistoryDoesNotEvictCache(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	nowSec := now.Unix()
	var includeBrandNew atomic.Bool

	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			if includeBrandNew.Load() {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[
					{
						"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
						"topics":[%q,%q,%q],
						"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
						"blockNumber":"0x63",
						"blockTimestamp":"0x%x",
						"transactionHash":"0xbrand_new"
					}
				]}`, erc20TransferTopic, "0x"+pad32EVMAddr(handlerTestEVMPayer), "0x"+pad32EVMAddr(handlerTestEVMAddr), nowSec-10)
				return
			}
			// Return a log at nowSec-600: inside the 7d window, but OLDER than the 1,000-row truncated cutoff (nowSec-300).
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[
				{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
					"blockNumber":"0x50",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xolder_than_truncation"
				}
			]}`, erc20TransferTopic, "0x"+pad32EVMAddr(handlerTestEVMPayer), "0x"+pad32EVMAddr(handlerTestEVMAddr), nowSec-600)
		}
	}))
	defer rpcSrv.Close()

	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})
	histKey := "pay:hist:eth:USDT:" + handlerTestEVMAddr
	h.cache.SetWithTTL(histKey, &cachedPayHistory{
		txs: []payTx{
			{TxHash: "0xrow1", Timestamp: time.Unix(nowSec-60, 0).UTC().Format(time.RFC3339)},
			{TxHash: "0xrow1000", Timestamp: time.Unix(nowSec-300, 0).UTC().Format(time.RFC3339)},
		},
		scope: payHistoryScope{Truncated: true},
		since: now.Add(-payHistoryWindow).Format(time.RFC3339),
	}, payHistoryCacheTTL)

	q := "asset=USDT&network=eth&address=" + handlerTestEVMAddr
	_ = payLive(t, h, q)
	if cached, ok := h.cache.Get(histKey); !ok || cached.(*cachedPayHistory).invalidated {
		t.Fatalf("expected truncated pay:hist cache to NOT be invalidated by unsettled tx older than 1000th row")
	}

	// Brand-new tx newer than oldest truncated row MUST invalidate pay:hist while keeping retained rows.
	includeBrandNew.Store(true)
	_ = payLive(t, h, q)
	h.payBgWG.Wait()
	if cached, ok := h.cache.Get(histKey); !ok || !cached.(*cachedPayHistory).invalidated {
		t.Fatalf("expected truncated pay:hist cache to be marked invalidated when a brand-new tx arrives after truncation cutoff")
	}
}

func TestPaymentCheckLiveKeepsAlertsAndLatestPast60sHistoryTTL(t *testing.T) {
	baseNow := time.Now().UTC().Truncate(time.Second)
	nowSec := baseNow.Unix()

	var (
		serveSecondFake atomic.Bool
		bsTokCalls      atomic.Int32
	)

	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			// Finalized is 0xc8 (200), so unsettled eth_getLogs only scans [150, 210],
			// missing block 20 (the settled payment & counterfeit token from 2h ago).
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0xc8","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		case "eth_getCode":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x"}`)
		}
	}))
	defer rpcSrv.Close()

	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") == "tokentx" {
			bsTokCalls.Add(1)
			extra := ""
			if serveSecondFake.Load() {
				extra = fmt.Sprintf(`,{
					"hash":"0xfake_usdt_2",
					"from":%q,
					"to":%q,
					"value":"900000000",
					"timeStamp":"%d",
					"contractAddress":"0xdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
					"blockNumber":"25",
					"tokenSymbol":"USDT",
					"tokenDecimal":"6"
				}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-1800)
			}
			fmt.Fprintf(w, `{"status":"1","message":"OK","result":[
				{
					"hash":"0xsettled_real",
					"from":%q,
					"to":%q,
					"value":"250000000",
					"timeStamp":"%d",
					"contractAddress":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"blockNumber":"20",
					"tokenSymbol":"USDT",
					"tokenDecimal":"6"
				},
				{
					"hash":"0xfake_usdt_1",
					"from":%q,
					"to":%q,
					"value":"500000000",
					"timeStamp":"%d",
					"contractAddress":"0xfeedfacefeedfacefeedfacefeedfacefeedface",
					"blockNumber":"21",
					"tokenSymbol":"USDT",
					"tokenDecimal":"6"
				}%s
			]}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-7200,
				handlerTestEVMPayer, handlerTestEVMAddr, nowSec-3600, extra)
			return
		}
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	origFresh := payHistoryCacheTTL
	origBg := payHistoryBgRefreshTTL
	payHistoryCacheTTL = 25 * time.Millisecond
	payHistoryBgRefreshTTL = 80 * time.Millisecond
	defer func() {
		payHistoryCacheTTL = origFresh
		payHistoryBgRefreshTTL = origBg
	}()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})
	q := "asset=USDT&network=eth&address=" + handlerTestEVMAddr

	recH := httptest.NewRecorder()
	h.PaymentCheckHistory(recH, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))
	if recH.Code != http.StatusOK || bsTokCalls.Load() != 1 {
		t.Fatalf("initial /history code=%d bsTokCalls=%d", recH.Code, bsTokCalls.Load())
	}

	// Past explicit /history TTL (25ms), before idle /live bg refresh TTL (80ms):
	// /live must keep serving Latest + 24h alerts WITHOUT triggering 60s steady-state bg refetches.
	time.Sleep(40 * time.Millisecond)
	serveSecondFake.Store(true)

	liveAfter60s := payLive(t, h, q)
	if liveAfter60s.Latest == nil || liveAfter60s.Latest.TxHash != "0xsettled_real" {
		t.Fatalf("after 60s TTL, live.Latest = %+v, want 0xsettled_real (must not vanish)", liveAfter60s.Latest)
	}
	if !liveAfter60s.HistoryWarm {
		t.Fatalf("expected HistoryWarm=true while retained entry is within idle bg refresh window")
	}
	if bsTokCalls.Load() != 1 {
		t.Fatalf("expected no idle /live bg refetch before payHistoryBgRefreshTTL, got bsTokCalls=%d", bsTokCalls.Load())
	}
	hasFake1 := false
	for _, a := range liveAfter60s.Alerts {
		if a.Code == "counterfeit_received" && a.TxHash == "0xfake_usdt_1" {
			hasFake1 = true
		}
	}
	if !hasFake1 {
		t.Fatalf("after 60s TTL, live.Alerts = %+v, want counterfeit_received for 0xfake_usdt_1 preserved", liveAfter60s.Alerts)
	}

	// Once idle /live bg refresh window (80ms) elapses, /live triggers a background refresh.
	time.Sleep(55 * time.Millisecond)
	_ = payLive(t, h, q)
	h.payBgWG.Wait()

	if bsTokCalls.Load() < 2 {
		t.Fatalf("expected background history refresh on stale pay:hist, got bsTokCalls=%d", bsTokCalls.Load())
	}
	liveRefreshed := payLive(t, h, q)
	hasFake2 := false
	for _, a := range liveRefreshed.Alerts {
		if a.Code == "counterfeit_received" && a.TxHash == "0xfake_usdt_2" {
			hasFake2 = true
		}
	}
	if !hasFake2 {
		t.Fatalf("after background refresh, live.Alerts = %+v, want 0xfake_usdt_2 included", liveRefreshed.Alerts)
	}
}

func TestPaymentCheckLiveRetainsAlertsWhenNewPaymentArrivesBeforeIndexerCatchesUp(t *testing.T) {
	nowSec := time.Now().UTC().Unix()
	var (
		serveUnsettledNew atomic.Bool
		indexerCaughtUp   atomic.Bool
	)

	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0xc8","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getCode":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x"}`)
		case "eth_getLogs":
			if serveUnsettledNew.Load() {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[{
					"address":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"topics":[%q,%q,%q],
					"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100",
					"blockNumber":"0xc7",
					"blockTimestamp":"0x%x",
					"transactionHash":"0xnew_payment"
				}]}`, erc20TransferTopic, "0x"+pad32EVMAddr(handlerTestEVMPayer), "0x"+pad32EVMAddr(handlerTestEVMAddr), nowSec-5)
				return
			}
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	defer rpcSrv.Close()

	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") == "tokentx" {
			extra := ""
			if indexerCaughtUp.Load() {
				extra = fmt.Sprintf(`,{
					"hash":"0xnew_payment",
					"from":%q,
					"to":%q,
					"value":"100000000",
					"timeStamp":"%d",
					"contractAddress":"0xdac17f958d2ee523a2206206994597c13d831ec7",
					"blockNumber":"199",
					"tokenSymbol":"USDT",
					"tokenDecimal":"6"
				}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-5)
			}
			fmt.Fprintf(w, `{"status":"1","message":"OK","result":[{
				"hash":"0xfake_alert",
				"from":%q,
				"to":%q,
				"value":"500000000",
				"timeStamp":"%d",
				"contractAddress":"0xfeedfacefeedfacefeedfacefeedfacefeedface",
				"blockNumber":"21",
				"tokenSymbol":"USDT",
				"tokenDecimal":"6"
			}%s]}`, handlerTestEVMPayer, handlerTestEVMAddr, nowSec-3600, extra)
			return
		}
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})
	q := "asset=USDT&network=eth&address=" + handlerTestEVMAddr

	// 1. Warm pay:hist with 0xfake_alert.
	recH1 := httptest.NewRecorder()
	h.PaymentCheckHistory(recH1, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))

	// 2. New payment arrives in eth_getLogs while Blockscout still lags behind.
	serveUnsettledNew.Store(true)
	poll1 := payLive(t, h, q)
	poll2 := payLive(t, h, q)
	for idx, resp := range []payLiveResponse{poll1, poll2} {
		if resp.Latest == nil || resp.Latest.TxHash != "0xnew_payment" {
			t.Fatalf("poll %d Latest = %+v, want 0xnew_payment", idx+1, resp.Latest)
		}
		sawFakeAlert := false
		for _, a := range resp.Alerts {
			if a.Code == "counterfeit_received" && a.TxHash == "0xfake_alert" {
				sawFakeAlert = true
			}
		}
		if !sawFakeAlert {
			t.Fatalf("poll %d dropped 24h counterfeit alert when new payment arrived: Alerts=%+v", idx+1, resp.Alerts)
		}
	}

	// 3. Once Blockscout catches up, explicit /history must NOT serve stale invalidated entry.
	indexerCaughtUp.Store(true)
	recH2 := httptest.NewRecorder()
	h.PaymentCheckHistory(recH2, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))
	var h2 payHistoryResponse
	_ = json.Unmarshal(recH2.Body.Bytes(), &h2)
	if len(h2.Txs) != 2 {
		t.Fatalf("refreshed history len = %d (%+v), want 2 (0xnew_payment + 0xfake_alert)", len(h2.Txs), h2.Txs)
	}
}

func TestPaymentCheckLiveFailedOutgoingLookalikeAlertWording(t *testing.T) {
	nowSec := time.Now().UTC().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0xc8","timestamp":"0x%x"}}`, nowSec)
		case "eth_call":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getCode":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x"}`)
		case "eth_getLogs":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	defer rpcSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, nil)
	histKey := "pay:hist:eth:USDT:" + handlerTestEVMAddr
	h.cache.SetWithTTL(histKey, &cachedPayHistory{
		txs: []payTx{
			{
				TxHash:       "0xfailed_to_mimic",
				Direction:    "out",
				Timestamp:    time.Unix(nowSec-60, 0).UTC().Format(time.RFC3339),
				Amount:       "100",
				Symbol:       "USDT",
				TokenTier:    tierNative,
				Counterparty: handlerTestEVMMimic,
				Block:        190,
				Failed:       true,
			},
			{
				TxHash:       "0xearlier_real",
				Direction:    "in",
				Timestamp:    time.Unix(nowSec-600, 0).UTC().Format(time.RFC3339),
				Amount:       "500",
				Symbol:       "USDT",
				TokenTier:    tierNative,
				Counterparty: handlerTestEVMPayer,
				Block:        150,
			},
		},
		since: time.Unix(nowSec, 0).UTC().Add(-payHistoryWindow).Format(time.RFC3339),
	}, payHistoryRetainTTL)

	resp := payLive(t, h, "asset=USDT&network=eth&address="+handlerTestEVMAddr)
	var gotMsg string
	for _, a := range resp.Alerts {
		if a.Code == "sent_to_lookalike" {
			gotMsg = a.Message
		}
	}
	if gotMsg == "" || strings.Contains(gotMsg, "was sent") || !strings.Contains(strings.ToLower(gotMsg), "failed") {
		t.Fatalf("failed outgoing sent_to_lookalike alert message = %q, want failed/attempted wording (never 'was sent')", gotMsg)
	}
}

func TestRunSafePayBgRefreshRecoversPanic(t *testing.T) {
	var wg sync.WaitGroup
	var ran atomic.Bool
	runSafePayBgRefresh(&wg, "eth", "USDT", func() {
		ran.Store(true)
		panic("simulated history parser panic")
	})
	wg.Wait()
	if !ran.Load() {
		t.Fatal("expected background function to run")
	}
}

func TestPaymentCheckLiveWiderOwnAddressScreening(t *testing.T) {
	const (
		poisonAddr   = "0xaaaa000000000000000000000000000000000001"
		mewAddr      = "0xaaaa000000000000000000000000000000000002"
		deployerAddr = "0xaaaa000000000000000000000000000000000003"
		frozenAddr   = "0xaaaa000000000000000000000000000000000004"
	)

	var (
		failFreezeRPC atomic.Bool
		liveFrozenRPC atomic.Bool
	)
	nowSec := time.Now().UTC().Unix()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","timestamp":"0x%x"}}`, nowSec)
		case "eth_getCode":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x"}`)
		case "eth_getBalance":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0"}`)
		case "eth_call":
			var callObj struct {
				Data string `json:"data"`
			}
			_ = json.Unmarshal(req.Params[0], &callObj)
			if strings.HasPrefix(strings.TrimPrefix(callObj.Data, "0x"), "e47d6060") {
				if failFreezeRPC.Load() {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				if liveFrozenRPC.Load() {
					fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000001"}`)
					return
				}
			}
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000000"}`)
		case "eth_getLogs":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		}
	}))
	defer rpcSrv.Close()

	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpcSrv.URL}}, map[string]string{"eth": bsSrv.URL})
	ctx := context.Background()
	now := time.Now().UTC()

	if err := h.risk.store.upsertLookalikes(ctx, "eth", []lookalikeRow{
		{Lookalike: poisonAddr, Imitated: handlerTestEVMPayer, Hits: 20, Victims: 7},
	}, "2026-10-06"); err != nil {
		t.Fatalf("upsertLookalikes: %v", err)
	}
	if err := h.risk.store.replaceList(ctx, "mew_darklist", []listEntry{
		{Address: mewAddr, Label: "Phishing"},
	}, "h1", now); err != nil {
		t.Fatalf("replaceList: %v", err)
	}
	if err := replaceFakeTokenDeployersTx(ctx, h.risk.store.db, "eth", []fakeTokenDeployerRow{
		{Address: deployerAddr, Contracts: 9, FirstSeen: "2026-01-01", LastSeen: "2026-09-01"},
	}, "2026-10-06", now); err != nil {
		t.Fatalf("replaceFakeTokenDeployersTx: %v", err)
	}
	if err := h.risk.store.insertStablecoinEvents(ctx, []stablecoinEvent{{
		TxHash: "0xfrz1", LogIndex: 1, Token: "USDT", Action: "freeze",
		Address: frozenAddr, BlockNumber: 50, BlockTime: "2026-10-01T00:00:00Z",
	}}, "2026-09-01", "2026-10-05", now); err != nil {
		t.Fatalf("insertStablecoinEvents: %v", err)
	}

	// 1. scam_lookalikes hit on own address -> critical own_address_poisoner
	rPoison := payLive(t, h, "asset=USDT&network=eth&address="+poisonAddr)
	if !hasAlertCodeSev(rPoison.Alerts, "own_address_poisoner", "critical") {
		t.Errorf("poisonAddr Alerts = %+v, want critical own_address_poisoner", rPoison.Alerts)
	}

	// 2. mew_darklist hit on own address -> warning own_address_flagged
	rMEW := payLive(t, h, "asset=USDT&network=eth&address="+mewAddr)
	if !hasAlertCodeSev(rMEW.Alerts, "own_address_flagged", "warning") {
		t.Errorf("mewAddr Alerts = %+v, want warning own_address_flagged", rMEW.Alerts)
	}

	// 3. fake_token_deployers hit on own address -> warning own_address_flagged
	rDep := payLive(t, h, "asset=USDT&network=eth&address="+deployerAddr)
	if !hasAlertCodeSev(rDep.Alerts, "own_address_flagged", "warning") {
		t.Errorf("deployerAddr Alerts = %+v, want warning own_address_flagged", rDep.Alerts)
	}

	// 4a. Checking ETH (no live freeze call) on USDT-frozen address -> warning own_address_frozen from local DB
	rFrozenETH := payLive(t, h, "asset=ETH&network=eth&address="+frozenAddr)
	if !hasAlertCodeSev(rFrozenETH.Alerts, "own_address_frozen", "warning") {
		t.Errorf("frozenAddr on ETH Alerts = %+v, want warning own_address_frozen", rFrozenETH.Alerts)
	}

	// 4b. Checking USDT when live RPC freeze call fails (502) -> critical own_address_frozen fallback from local DB
	failFreezeRPC.Store(true)
	rFrozenFallback := payLive(t, h, "asset=USDT&network=eth&address="+frozenAddr)
	if !hasAlertCodeSev(rFrozenFallback.Alerts, "own_address_frozen", "critical") {
		t.Errorf("frozenAddr on USDT with live RPC error Alerts = %+v, want critical own_address_frozen fallback", rFrozenFallback.Alerts)
	}

	// 4c. Checking USDT when live RPC freeze call succeeds with Frozen=true -> single critical own_address_frozen (no duplicate)
	failFreezeRPC.Store(false)
	liveFrozenRPC.Store(true)
	rFrozenBoth := payLive(t, h, "asset=USDT&network=eth&address="+frozenAddr)
	if n := countAlertCode(rFrozenBoth.Alerts, "own_address_frozen"); n != 1 {
		t.Errorf("frozenAddr with both live & local freeze count = %d (%+v), want 1", n, rFrozenBoth.Alerts)
	}

	// 4d. Checking USDT when live RPC freeze call succeeds with Frozen=false (unfrozen on-chain since daily sync) -> 0 own_address_frozen alerts
	liveFrozenRPC.Store(false)
	rUnfrozenLive := payLive(t, h, "asset=USDT&network=eth&address="+frozenAddr)
	if n := countAlertCode(rUnfrozenLive.Alerts, "own_address_frozen"); n != 0 {
		t.Errorf("frozenAddr unfrozen live count = %d (%+v), want 0", n, rUnfrozenLive.Alerts)
	}
}

func hasAlertCodeSev(alerts []payAlert, code, sev string) bool {
	for _, a := range alerts {
		if a.Code == code && a.Severity == sev {
			return true
		}
	}
	return false
}

func countAlertCode(alerts []payAlert, code string) int {
	n := 0
	for _, a := range alerts {
		if a.Code == code {
			n++
		}
	}
	return n
}

func TestPaymentCheckLiveCounterpartyListedAlert(t *testing.T) {
	nowSec := time.Now().UTC().Unix()
	rpc, _ := fakeEVMLiveRPC(t, "0x", 0)
	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpc.URL}}, nil)

	const sanctionedPeer = "0xbbbb00000000000000000000000000000000beef"
	ctx := context.Background()
	if err := h.risk.store.replaceList(ctx, "ofac", []listEntry{{Address: sanctionedPeer, Label: "SDN"}}, "h1", time.Now().UTC()); err != nil {
		t.Fatalf("replaceList: %v", err)
	}
	if err := h.risk.store.upsertLookalikes(ctx, "eth", []lookalikeRow{
		{Lookalike: sanctionedPeer, Imitated: handlerTestEVMPayer, Hits: 5, Victims: 2},
	}, "2026-10-06"); err != nil {
		t.Fatalf("upsertLookalikes: %v", err)
	}

	histKey := "pay:hist:eth:USDT:" + handlerTestEVMAddr
	h.cache.SetWithTTL(histKey, &cachedPayHistory{
		txs: []payTx{{
			TxHash:        "0xfrom_ofac",
			Direction:     "in",
			Timestamp:     time.Unix(nowSec-120, 0).UTC().Format(time.RFC3339),
			Amount:        "250",
			Symbol:        "USDT",
			TokenContract: "0xdac17f958d2ee523a2206206994597c13d831ec7",
			TokenTier:     tierNative,
			Counterparty:  sanctionedPeer,
			Block:         95,
		}},
		since: time.Unix(nowSec, 0).UTC().Add(-payHistoryWindow).Format(time.RFC3339),
	}, payHistoryRetainTTL)

	resp := payLive(t, h, "asset=USDT&network=eth&address="+handlerTestEVMAddr)
	var got *payAlert
	for i := range resp.Alerts {
		if resp.Alerts[i].TxHash == "0xfrom_ofac" {
			got = &resp.Alerts[i]
		}
	}
	// Must win over warning poisoning_received (lookalike_known) on the same tx_hash!
	if got == nil || got.Code != "counterparty_listed" || got.Severity != "critical" || got.Address != sanctionedPeer {
		t.Fatalf("alert for 0xfrom_ofac = %+v, want critical counterparty_listed with Address=%s", got, sanctionedPeer)
	}
}

func TestPaymentCheckLiveEIP7702DelegateEscalation(t *testing.T) {
	t.Run("blockscout_flagged_escalates_and_never_sends_user_addr", func(t *testing.T) {
		rpc, _ := fakeEVMLiveRPC(t, eip7702TestCode, 0)
		var delegateHits, userAddrLeaks atomic.Int32
		bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(strings.ToLower(r.URL.String()), strings.TrimPrefix(handlerTestEVMAddr, "0x")) {
				userAddrLeaks.Add(1)
			}
			if r.URL.Path == "/api/v2/addresses/"+eip7702TestDelegate {
				delegateHits.Add(1)
				w.Write([]byte(`{"is_contract":true,"is_scam":true,"reputation":"scam","public_tags":[{"display_name":"Drainer"}]}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer bsSrv.Close()

		h := newTestPaymentAPIHandler(t, map[string][]string{"base": {rpc.URL}}, map[string]string{"base": bsSrv.URL})
		q := "asset=USDC&network=base&address=" + handlerTestEVMAddr
		resp := payLive(t, h, q)
		_ = payLive(t, h, q) // 2nd poll should use cached delegate metadata

		if userAddrLeaks.Load() != 0 {
			t.Fatalf("Blockscout received user receiving address %d times, want 0", userAddrLeaks.Load())
		}
		if delegateHits.Load() != 1 {
			t.Errorf("Blockscout delegate lookups = %d across 2 polls, want 1 (cached)", delegateHits.Load())
		}
		if !hasAlertCodeSev(resp.Alerts, "own_address_eip7702", "critical") {
			t.Fatalf("Alerts = %+v, want critical own_address_eip7702 when delegate is flagged on Blockscout", resp.Alerts)
		}
	})

	t.Run("local_risk_hit_escalates_without_blockscout", func(t *testing.T) {
		rpc, _ := fakeEVMLiveRPC(t, eip7702TestCode, 0)
		h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpc.URL}}, nil)
		if err := h.risk.store.replaceList(context.Background(), "ofac", []listEntry{{Address: eip7702TestDelegate, Label: "SDN"}}, "h", time.Now().UTC()); err != nil {
			t.Fatalf("replaceList: %v", err)
		}
		resp := payLive(t, h, "asset=USDT&network=eth&address="+handlerTestEVMAddr)
		if !hasAlertCodeSev(resp.Alerts, "own_address_eip7702", "critical") {
			t.Fatalf("Alerts = %+v, want critical own_address_eip7702 when delegate is on local OFAC list", resp.Alerts)
		}
	})

	t.Run("verified_named_delegate_and_transient_bs_error_retry", func(t *testing.T) {
		rpc, _ := fakeEVMLiveRPC(t, eip7702TestCode, 0)
		var shouldFail atomic.Bool
		shouldFail.Store(true)
		var calls atomic.Int32
		bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if shouldFail.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Write([]byte(`{"is_contract":true,"is_verified":true,"name":"AmbireAccount7702","is_scam":false,"reputation":"ok"}`))
		}))
		defer bsSrv.Close()

		h := newTestPaymentAPIHandler(t, map[string][]string{"base": {rpc.URL}}, map[string]string{"base": bsSrv.URL})
		q := "asset=USDC&network=base&address=" + handlerTestEVMAddr

		// 1st poll: Blockscout fails -> warning still emitted, failure NOT cached.
		r1 := payLive(t, h, q)
		if !hasAlertCodeSev(r1.Alerts, "own_address_eip7702", "warning") {
			t.Fatalf("1st poll Alerts = %+v, want warning own_address_eip7702", r1.Alerts)
		}

		// 2nd poll: Blockscout succeeds -> retries and includes verified contract name while keeping warning.
		shouldFail.Store(false)
		r2 := payLive(t, h, q)
		if calls.Load() != 2 {
			t.Errorf("Blockscout delegate calls = %d, want 2 (retried after 502)", calls.Load())
		}
		var msg string
		for _, a := range r2.Alerts {
			if a.Code == "own_address_eip7702" && a.Severity == "warning" {
				msg = a.Message
			}
		}
		if !strings.Contains(msg, "AmbireAccount7702") {
			t.Fatalf("2nd poll EIP-7702 alert message = %q, want verified contract name AmbireAccount7702", msg)
		}
	})
}

func TestPaymentCheckChecksumWarning(t *testing.T) {
	rpc, _ := fakeEVMLiveRPC(t, "0x", 0)
	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpc.URL}}, nil)

	const (
		validChecksum = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
		badChecksum   = "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaED"
	)

	check := func(addr string, wantWarn bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.PaymentCheckLive(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/live?asset=USDT&network=eth&address="+addr, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Address         string `json:"address"`
			ChecksumWarning bool   `json:"checksum_warning"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.Address != strings.ToLower(addr) {
			t.Errorf("Address = %q, want %q", out.Address, strings.ToLower(addr))
		}
		if out.ChecksumWarning != wantWarn {
			t.Errorf("addr %q ChecksumWarning = %v, want %v", addr, out.ChecksumWarning, wantWarn)
		}
	}

	check(badChecksum, true)
	check(validChecksum, false)
	check(strings.ToLower(validChecksum), false)
	check("0x"+strings.ToUpper(validChecksum[2:]), false)

	recHist := httptest.NewRecorder()
	h.PaymentCheckHistory(recHist, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=USDT&network=eth&address="+badChecksum, nil))
	var histOut payHistoryResponse
	if err := json.Unmarshal(recHist.Body.Bytes(), &histOut); err != nil {
		t.Fatalf("unmarshal history: %v", err)
	}
	if !histOut.ChecksumWarning || histOut.Address != strings.ToLower(badChecksum) {
		t.Errorf("/history ChecksumWarning=%v Address=%q, want true / lowercase", histOut.ChecksumWarning, histOut.Address)
	}
}

func TestPaymentCheckLiveBgRefreshFailureBackoff(t *testing.T) {
	rpc, _ := fakeEVMLiveRPC(t, "0x", 0)
	var bsCalls atomic.Int32
	var failBS atomic.Bool

	bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") == "tokentx" {
			bsCalls.Add(1)
		}
		if failBS.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	}))
	defer bsSrv.Close()

	origBg := payHistoryBgRefreshTTL
	payHistoryBgRefreshTTL = 20 * time.Millisecond
	defer func() { payHistoryBgRefreshTTL = origBg }()

	h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpc.URL}}, map[string]string{"eth": bsSrv.URL})
	q := "asset=USDT&network=eth&address=" + handlerTestEVMAddr

	// Warm pay:hist cache.
	recH := httptest.NewRecorder()
	h.PaymentCheckHistory(recH, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))
	if bsCalls.Load() != 1 {
		t.Fatalf("initial bsCalls = %d, want 1", bsCalls.Load())
	}

	// Let bgFreshUntil expire while Blockscout goes down.
	time.Sleep(35 * time.Millisecond)
	failBS.Store(true)

	// 1st /live triggers background refresh which fails; subsequent immediate /live polls must back off!
	_ = payLive(t, h, q)
	h.payBgWG.Wait()
	callsAfterFirstBg := bsCalls.Load()
	if callsAfterFirstBg != 2 {
		t.Fatalf("bsCalls after 1st bg refresh = %d, want 2", callsAfterFirstBg)
	}

	_ = payLive(t, h, q)
	h.payBgWG.Wait()
	if bsCalls.Load() != callsAfterFirstBg {
		t.Fatalf("expected failed idle bg refresh to back off instead of retrying on every poll; bsCalls went %d -> %d", callsAfterFirstBg, bsCalls.Load())
	}
}

func TestPaymentCheckLiveSolanaATAOwnerAndDelegate(t *testing.T) {
	const (
		solSelf      = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		solOther     = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
		solCloseOnly = "4fYNw3dojWmQ4dXtSGE9epjRGy9pFSx62YypT7avPYvA"
	)
	nowSec := time.Now().UTC().Unix()
	var ataInfoJSON atomic.Value

	solSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "getSlot":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":454805000}`))
		case "getBlockTime":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%d}`, nowSec)
		case "getAccountInfo":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":{"owner":"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA","data":{"program":"spl-token","parsed":{"type":"account","info":%s}}}}}`, ataInfoJSON.Load().(string))
		case "getMultipleAccounts":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":[{"data":{"parsed":{"info":{"state":"initialized"}}}}]}}`))
		case "getTokenAccountsByOwner":
			w.WriteHeader(http.StatusForbidden)
		case "getSignaturesForAddress":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer solSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"sol": {solSrv.URL}}, nil)
	q := "asset=USDC&network=sol&address=" + solSelf

	// 1. closeAuthority set to a third party while owner == solSelf and no delegate -> MUST NOT alert!
	ataInfoJSON.Store(fmt.Sprintf(`{"owner":%q,"closeAuthority":%q,"tokenAmount":{"amount":"25000000","decimals":6}}`, solSelf, solCloseOnly))
	rClose := payLive(t, h, q)
	if len(rClose.Alerts) != 0 {
		t.Fatalf("closeAuthority-only ATA produced Alerts = %+v, want none (closeAuthority can only close empty accounts)", rClose.Alerts)
	}

	// 2. Delegate set with 0 delegatedAmount -> MUST NOT alert!
	ataInfoJSON.Store(fmt.Sprintf(`{"owner":%q,"delegate":%q,"delegatedAmount":{"amount":"0","decimals":6},"tokenAmount":{"amount":"25000000","decimals":6}}`, solSelf, solOther))
	rZeroDel := payLive(t, h, q)
	if len(rZeroDel.Alerts) != 0 {
		t.Fatalf("zero-allowance delegate produced Alerts = %+v, want none", rZeroDel.Alerts)
	}

	// 3. Canonical ATA owner reassigned to solOther -> critical own_address_ata_owner!
	ataInfoJSON.Store(fmt.Sprintf(`{"owner":%q,"tokenAmount":{"amount":"25000000","decimals":6}}`, solOther))
	rHijack := payLive(t, h, q)
	var ownerAlert *payAlert
	for i := range rHijack.Alerts {
		if rHijack.Alerts[i].Code == "own_address_ata_owner" {
			ownerAlert = &rHijack.Alerts[i]
		}
	}
	if ownerAlert == nil || ownerAlert.Severity != "critical" || ownerAlert.Address != solOther {
		t.Fatalf("ATA owner mismatch Alerts = %+v, want critical own_address_ata_owner with Address=%s", rHijack.Alerts, solOther)
	}

	// 4. Active positive delegate (50 USDC) to unflagged address -> warning own_address_ata_delegate!
	ataInfoJSON.Store(fmt.Sprintf(`{"owner":%q,"delegate":%q,"delegatedAmount":{"amount":"50000000","decimals":6},"tokenAmount":{"amount":"25000000","decimals":6}}`, solSelf, solOther))
	rDelWarn := payLive(t, h, q)
	var delAlert *payAlert
	for i := range rDelWarn.Alerts {
		if rDelWarn.Alerts[i].Code == "own_address_ata_delegate" {
			delAlert = &rDelWarn.Alerts[i]
		}
	}
	if delAlert == nil || delAlert.Severity != "warning" || delAlert.Address != solOther || !strings.Contains(delAlert.Message, "50 USDC") {
		t.Fatalf("active delegate Alerts = %+v, want warning own_address_ata_delegate mentioning 50 USDC and Address=%s", rDelWarn.Alerts, solOther)
	}

	// 5. Same delegate on local OFAC list -> escalates own_address_ata_delegate to critical!
	if err := h.risk.store.replaceList(context.Background(), "ofac", []listEntry{{Address: solOther, Label: "SDN"}}, "h1", time.Now().UTC()); err != nil {
		t.Fatalf("replaceList: %v", err)
	}
	rDelCrit := payLive(t, h, q)
	if !hasAlertCodeSev(rDelCrit.Alerts, "own_address_ata_delegate", "critical") {
		t.Fatalf("OFAC delegate Alerts = %+v, want critical own_address_ata_delegate", rDelCrit.Alerts)
	}
}

func TestPaymentCheckLiveTronAccountPermissions(t *testing.T) {
	const (
		tronSelf    = handlerTestTronAddr // T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb
		tronPartner = handlerTestTronPay  // TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t
		tronPartHex = "41a614f803b6fd780986a42c78ec9c7f77e6ded13c"
	)
	nowMs := time.Now().UTC().UnixMilli()
	var (
		accountBody     atomic.Value
		failGetAccount  atomic.Bool
		getAccountCalls atomic.Int32
	)
	accountBody.Store(`{}`)

	tronSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/wallet/getnowblock":
			fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":1000,"timestamp":%d}}}`, nowMs)
		case r.URL.Path == "/walletsolidity/getnowblock":
			fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":980,"timestamp":%d}}}`, nowMs-60000)
		case r.URL.Path == "/wallet/getaccount":
			getAccountCalls.Add(1)
			if failGetAccount.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Write([]byte(accountBody.Load().(string)))
		case r.URL.Path == "/walletsolidity/getaccount":
			w.Write([]byte(`{"address":` + fmt.Sprintf("%q", tronSelf) + `,"balance":10000000}`))
		case r.URL.Path == "/wallet/triggerconstantcontract" || r.URL.Path == "/walletsolidity/triggerconstantcontract":
			fmt.Fprint(w, `{"result":{"result":true},"constant_result":["0000000000000000000000000000000000000000000000000000000000000000"]}`)
		case strings.HasSuffix(r.URL.Path, "/transactions/trc20") || strings.HasSuffix(r.URL.Path, "/transactions"):
			fmt.Fprint(w, `{"data":[],"meta":{}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(tronSrv.Close)

	origTronURL := tronGridBaseURL
	tronGridBaseURL = tronSrv.URL
	t.Cleanup(func() { tronGridBaseURL = origTronURL })

	h := newTestPaymentAPIHandler(t, nil, nil)

	// 1. Unactivated account `{}` on USDT -> 0 alerts, tron_permission source "ok", cached across polls!
	qUSDT := "asset=USDT&network=tron&address=" + tronSelf
	r1 := payLive(t, h, qUSDT)
	_ = payLive(t, h, qUSDT)
	if len(r1.Alerts) != 0 {
		t.Fatalf("unactivated TRON account Alerts = %+v, want none", r1.Alerts)
	}
	if src := payLiveSource(t, r1, "tron_permission"); src.Status != "ok" {
		t.Fatalf("tron_permission source = %+v, want ok", src)
	}
	if getAccountCalls.Load() != 1 {
		t.Errorf("USDT /wallet/getaccount calls across 2 polls = %d, want 1 (cached)", getAccountCalls.Load())
	}

	// 2. Default single-owner account -> 0 alerts
	h.cache.Delete("pay:tronperm:" + tronSelf)
	accountBody.Store(fmt.Sprintf(`{
		"address":%q,
		"balance":25000000,
		"owner_permission":{"permission_name":"owner","threshold":1,"keys":[{"address":%q,"weight":1}]},
		"active_permission":[{"permission_name":"active","threshold":1,"keys":[{"address":%q,"weight":1}]}]
	}`, tronSelf, tronSelf, tronSelf))
	rDefault := payLive(t, h, qUSDT)
	if len(rDefault.Alerts) != 0 {
		t.Fatalf("default single-key TRON account Alerts = %+v, want none", rDefault.Alerts)
	}

	// 3. 2-of-2 multisig lock (self weight 1 < threshold 2) -> critical own_address_tron_permission!
	h.cache.Delete("pay:tronperm:" + tronSelf)
	accountBody.Store(fmt.Sprintf(`{
		"address":%q,
		"owner_permission":{"permission_name":"owner","threshold":2,"keys":[{"address":%q,"weight":1},{"address":%q,"weight":1}]}
	}`, tronSelf, tronSelf, tronPartner))
	rLock := payLive(t, h, qUSDT)
	var lockAlert *payAlert
	for i := range rLock.Alerts {
		if rLock.Alerts[i].Code == "own_address_tron_permission" {
			lockAlert = &rLock.Alerts[i]
		}
	}
	if lockAlert == nil || lockAlert.Severity != "critical" || lockAlert.Address != tronPartner {
		t.Fatalf("2-of-2 locked TRON account Alerts = %+v, want critical own_address_tron_permission with Address=%s", rLock.Alerts, tronPartner)
	}

	// 4. Stealth active_permission hijack (owner is self 1-of-1, active is attacker 1-of-1 where self weight 0 < 1) -> critical!
	h.cache.Delete("pay:tronperm:" + tronSelf)
	accountBody.Store(fmt.Sprintf(`{
		"address":%q,
		"owner_permission":{"permission_name":"owner","threshold":1,"keys":[{"address":%q,"weight":1}]},
		"active_permission":[{"permission_name":"active0","threshold":1,"keys":[{"address":%q,"weight":1}]}]
	}`, tronSelf, tronSelf, tronPartHex))
	rActiveHijack := payLive(t, h, qUSDT)
	var activeAlert *payAlert
	for i := range rActiveHijack.Alerts {
		if rActiveHijack.Alerts[i].Code == "own_address_tron_permission" {
			activeAlert = &rActiveHijack.Alerts[i]
		}
	}
	if activeAlert == nil || activeAlert.Severity != "critical" || activeAlert.Address != tronPartner {
		t.Fatalf("stealth active_permission hijack Alerts = %+v, want critical own_address_tron_permission with normalized base58 Address=%s", rActiveHijack.Alerts, tronPartner)
	}

	// 5a. 1-of-2 multisig on TRX where foreign key ALSO has weight 1 >= threshold 1 (can move TRX alone!) -> critical!
	h.cache.Delete("pay:tronperm:" + tronSelf)
	getAccountCalls.Store(0)
	accountBody.Store(fmt.Sprintf(`{
		"address":%q,
		"balance":25000000,
		"owner_permission":{"permission_name":"owner","threshold":1,"keys":[{"address":%q,"weight":1},{"address":%q,"weight":1}]}
	}`, tronSelf, tronSelf, tronPartHex))
	rForeignSoloTRX := payLive(t, h, "asset=TRX&network=tron&address="+tronSelf)
	if getAccountCalls.Load() != 1 {
		t.Errorf("TRX /live /wallet/getaccount calls = %d, want 1 (shared with balance fetch)", getAccountCalls.Load())
	}
	if !hasAlertCodeSev(rForeignSoloTRX.Alerts, "own_address_tron_permission", "critical") {
		t.Fatalf("1-of-2 multisig where foreign key meets threshold alone Alerts = %+v, want critical own_address_tron_permission", rForeignSoloTRX.Alerts)
	}

	// 5b. Threshold 2 where self has weight 2 (>= 2) and backup co-signer has weight 1 (< 2, cannot act alone!) -> warning!
	h.cache.Delete("pay:tronperm:" + tronSelf)
	accountBody.Store(fmt.Sprintf(`{
		"address":%q,
		"balance":25000000,
		"owner_permission":{"permission_name":"owner","threshold":2,"keys":[{"address":%q,"weight":2},{"address":%q,"weight":1}]}
	}`, tronSelf, tronSelf, tronPartHex))
	rBackupCosigner := payLive(t, h, "asset=TRX&network=tron&address="+tronSelf)
	if hasAlertCodeSev(rBackupCosigner.Alerts, "own_address_tron_permission", "critical") || !hasAlertCodeSev(rBackupCosigner.Alerts, "own_address_tron_permission", "warning") {
		t.Fatalf("weighted co-signer below threshold Alerts = %+v, want warning own_address_tron_permission", rBackupCosigner.Alerts)
	}

	// 6. Upstream /wallet/getaccount failure on USDT -> tron_permission source reports error and is NOT cached!
	h.cache.Delete("pay:tronperm:" + tronSelf)
	failGetAccount.Store(true)
	rErr := payLive(t, h, qUSDT)
	if src := payLiveSource(t, rErr, "tron_permission"); src.Status != "error" || src.Error != "upstream_http_502" {
		t.Fatalf("failed /wallet/getaccount source = %+v, want status=error error=upstream_http_502", src)
	}
	failGetAccount.Store(false)

	// 7. Energy-rental / staking-only active_permission operations bitmask (e.g. FreezeBalanceV2=54, DelegateResource=57, UnDelegateResource=58 -> byte 6=0x40, byte 7=0x06):
	// cannot move TRX/TRC-20 or update permissions -> must be warning, NOT critical!
	h.cache.Delete("pay:tronperm:" + tronSelf)
	const stakeAndDelegateOnlyOps = "0000000000004006000000000000000000000000000000000000000000000000"
	accountBody.Store(fmt.Sprintf(`{
		"address":%q,
		"owner_permission":{"permission_name":"owner","threshold":1,"keys":[{"address":%q,"weight":1}]},
		"active_permission":[{"permission_name":"energy_rental","threshold":1,"operations":%q,"keys":[{"address":%q,"weight":1}]}]
	}`, tronSelf, tronSelf, stakeAndDelegateOnlyOps, tronPartner))
	rEnergyRental := payLive(t, h, qUSDT)
	if hasAlertCodeSev(rEnergyRental.Alerts, "own_address_tron_permission", "critical") || !hasAlertCodeSev(rEnergyRental.Alerts, "own_address_tron_permission", "warning") {
		t.Fatalf("energy-rental active_permission Alerts = %+v, want warning (never critical)", rEnergyRental.Alerts)
	}

	// 8. Active permission with TriggerSmartContract (31), AccountPermissionUpdateContract (46), TransferContract (1), or WitnessCreateContract (5 -> byte 0 = 0x20, burns 9,999 TRX) -> critical!
	for name, opsHex := range map[string]string{
		"trigger_smart_contract_31": "0000008000000000000000000000000000000000000000000000000000000000",
		"permission_update_46":      "0000000000400000000000000000000000000000000000000000000000000000",
		"transfer_trx_1":            "0200000000000000000000000000000000000000000000000000000000000000",
		"witness_create_5":          "2000000000000000000000000000000000000000000000000000000000000000",
	} {
		h.cache.Delete("pay:tronperm:" + tronSelf)
		accountBody.Store(fmt.Sprintf(`{
			"address":%q,
			"owner_permission":{"permission_name":"owner","threshold":1,"keys":[{"address":%q,"weight":1}]},
			"active_permission":[{"permission_name":%q,"threshold":1,"operations":%q,"keys":[{"address":%q,"weight":1}]}]
		}`, tronSelf, tronSelf, name, opsHex, tronPartner))
		rDanger := payLive(t, h, qUSDT)
		if !hasAlertCodeSev(rDanger.Alerts, "own_address_tron_permission", "critical") {
			t.Fatalf("%s active_permission Alerts = %+v, want critical own_address_tron_permission", name, rDanger.Alerts)
		}
	}
}

func TestPaymentCheckLiveEIP7702DelegateEnrichmentFailureSurfacesSourceError(t *testing.T) {
	t.Run("blockscout_failure_marks_eip7702_source_error", func(t *testing.T) {
		rpc, _ := fakeEVMLiveRPC(t, eip7702TestCode, 0)
		bsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer bsSrv.Close()

		h := newTestPaymentAPIHandler(t, map[string][]string{"base": {rpc.URL}}, map[string]string{"base": bsSrv.URL})
		resp := payLive(t, h, "asset=USDC&network=base&address="+handlerTestEVMAddr)
		if src := payLiveSource(t, resp, "eip7702"); src.Status != "error" || src.Error != "upstream_http_502" {
			t.Fatalf("eip7702 source when delegate Blockscout fails = %+v, want status=error error=upstream_http_502", src)
		}
	})

	t.Run("local_db_failure_marks_local_and_eip7702_error", func(t *testing.T) {
		rpc, _ := fakeEVMLiveRPC(t, eip7702TestCode, 0)
		h := newTestPaymentAPIHandler(t, map[string][]string{"eth": {rpc.URL}}, nil)
		if err := h.risk.store.db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		resp := payLive(t, h, "asset=USDT&network=eth&address="+handlerTestEVMAddr)
		if src := payLiveSource(t, resp, "local"); src.Status != "error" {
			t.Fatalf("local source = %+v, want error", src)
		}
		if src := payLiveSource(t, resp, "eip7702"); src.Status != "error" {
			t.Fatalf("eip7702 source when delegate local screening fails = %+v, want error", src)
		}
	})
}

func TestPaymentCheckLiveSolanaATAPrefersConfirmedOverProcessedRollback(t *testing.T) {
	const (
		solSelf  = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		solOther = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	)
	nowSec := time.Now().UTC().Unix()
	solSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "getSlot":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":454805000}`))
		case "getBlockTime":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%d}`, nowSec)
		case "getAccountInfo":
			var cfg map[string]string
			_ = json.Unmarshal(req.Params[len(req.Params)-1], &cfg)
			if cfg["commitment"] == "processed" {
				// Unconfirmed processed-only state shows solOther, while confirmed shows solSelf!
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805001},"value":{"owner":"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA","data":{"program":"spl-token","parsed":{"type":"account","info":{"owner":%q,"tokenAmount":{"amount":"25000000","decimals":6}}}}}}}`, solOther)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":{"owner":"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA","data":{"program":"spl-token","parsed":{"type":"account","info":{"owner":%q,"tokenAmount":{"amount":"25000000","decimals":6}}}}}}}`, solSelf)
		case "getMultipleAccounts":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":[{"data":{"parsed":{"info":{"state":"initialized"}}}}]}}`))
		case "getTokenAccountsByOwner":
			w.WriteHeader(http.StatusForbidden)
		case "getSignaturesForAddress":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer solSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"sol": {solSrv.URL}}, nil)
	resp := payLive(t, h, "asset=USDC&network=sol&address="+solSelf)
	if len(resp.Alerts) != 0 {
		t.Fatalf("processed-only unconfirmed state fired Alerts = %+v, want none when confirmed commitment still has owner == solSelf", resp.Alerts)
	}
}

func TestPaymentCheckLiveSolanaNonCanonicalTokenBalances(t *testing.T) {
	const (
		solSelf  = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		auxAcct  = "4fYNw3dojWmQ4dXtSGE9epjRGy9pFSx62YypT7avPYvA"
		solDel   = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
		usdcMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	)
	canonicalATA, err := deriveSolanaATA(solSelf, usdcMint)
	if err != nil {
		t.Fatalf("deriveSolanaATA: %v", err)
	}
	nowSec := time.Now().UTC().Unix()
	var (
		byOwnerCalls atomic.Int32
		includeAux   atomic.Bool
		failByOwner  atomic.Bool
	)

	solSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "getSlot":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":454805000}`))
		case "getBlockTime":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%d}`, nowSec)
		case "getAccountInfo":
			// Canonical ATA holds 50 USDC across all 3 commitments.
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":{"owner":"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA","data":{"program":"spl-token","parsed":{"type":"account","info":{"owner":%q,"tokenAmount":{"amount":"50000000","decimals":6}}}}}}}`, solSelf)
		case "getTokenAccountsByOwner":
			byOwnerCalls.Add(1)
			if failByOwner.Load() {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"Indexed requests require a personal token"}}`))
				return
			}
			if !includeAux.Load() {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":[
					{"pubkey":%q,"account":{"data":{"program":"spl-token","parsed":{"type":"account","info":{"owner":%q,"state":"initialized","tokenAmount":{"amount":"50000000","decimals":6}}}}}}
				]}}`, canonicalATA, solSelf)
				return
			}
			// Canonical ATA (50 USDC) + non-canonical token account auxAcct (40 USDC confirmed, with 20 USDC delegate approval to solDel).
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":[
				{"pubkey":%q,"account":{"data":{"program":"spl-token","parsed":{"type":"account","info":{"owner":%q,"state":"initialized","tokenAmount":{"amount":"50000000","decimals":6}}}}}},
				{"pubkey":%q,"account":{"data":{"program":"spl-token","parsed":{"type":"account","info":{"owner":%q,"state":"initialized","delegate":%q,"delegatedAmount":{"amount":"20000000","decimals":6},"tokenAmount":{"amount":"40000000","decimals":6}}}}}}
			]}}`, canonicalATA, solSelf, auxAcct, solSelf, solDel)
		case "getMultipleAccounts":
			var cfg map[string]string
			_ = json.Unmarshal(req.Params[len(req.Params)-1], &cfg)
			// auxAcct has 30 USDC finalized, 40 USDC confirmed (+10 safe), 35 USDC processed (-5 latest).
			amt := "40000000"
			switch cfg["commitment"] {
			case "finalized":
				amt = "30000000"
			case "processed":
				amt = "35000000"
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454805000},"value":[
				{"data":{"program":"spl-token","parsed":{"type":"account","info":{"owner":%q,"state":"initialized","tokenAmount":{"amount":%q,"decimals":6}}}}}
			]}}`, solSelf, amt)
		case "getSignaturesForAddress":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer solSrv.Close()

	h := newTestPaymentAPIHandler(t, map[string][]string{"sol": {solSrv.URL}}, nil)
	q := "asset=USDC&network=sol&address=" + solSelf

	// 1. Canonical-only wallet: 1 balance row (50 USDC), 1 shared getTokenAccountsByOwner call.
	r1 := payLive(t, h, q)
	if byOwnerCalls.Load() != 1 {
		t.Fatalf("getTokenAccountsByOwner calls = %d, want 1", byOwnerCalls.Load())
	}
	if len(r1.Balance) != 1 || r1.Balance[0].Finalized != "50" {
		t.Fatalf("canonical-only Balance = %+v, want single 50 USDC row", r1.Balance)
	}

	// 2. Wallet with non-canonical token account: 2nd balance row surfaces 30 finalized / +10 safe / -5 latest, AND delegate alert fires!
	includeAux.Store(true)
	r2 := payLive(t, h, q)
	if len(r2.Balance) != 2 {
		t.Fatalf("Balance with non-canonical account = %+v, want 2 rows (canonical + non-canonical)", r2.Balance)
	}
	auxRow := r2.Balance[1]
	if !strings.Contains(auxRow.Label, "non-canonical") || auxRow.Contract != auxAcct ||
		auxRow.Finalized != "30" || auxRow.SafeDelta != "+10" || auxRow.LatestDelta != "-5" {
		t.Fatalf("non-canonical Balance row = %+v, want Contract=%s Finalized=30 SafeDelta=+10 LatestDelta=-5", auxRow, auxAcct)
	}
	if !hasAlertCodeSev(r2.Alerts, "own_address_ata_delegate", "warning") {
		t.Fatalf("Alerts = %+v, want warning own_address_ata_delegate from non-canonical account delegate", r2.Alerts)
	}

	// 3. When getTokenAccountsByOwner fails on all RPCs (e.g. publicnode rejecting indexed requests),
	// canonical row still succeeds AND a degraded non-canonical row surfaces the error (never silently indistinguishable from "none exist").
	failByOwner.Store(true)
	r3 := payLive(t, h, q)
	if len(r3.Balance) != 2 || r3.Balance[0].Error != "" || r3.Balance[0].Finalized != "50" || r3.Balance[1].Error != "indexed_rpc_disabled" {
		t.Fatalf("Balance when getTokenAccountsByOwner fails = %+v, want canonical 50 USDC + degraded non-canonical row with Error=indexed_rpc_disabled", r3.Balance)
	}
	if r3.BalanceError != "" {
		t.Errorf("top-level BalanceError = %q, want empty when canonical row succeeded", r3.BalanceError)
	}
}

func TestPaymentCheckLiveBTCMultiInputScreening(t *testing.T) {
	const (
		btcSelf  = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
		btcClean = "bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh"
		btcOFAC  = "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq"
		btcPrior = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
		btcMimic = "1A1zP9999999999999999999999999vfNa"
	)
	nowSec := time.Now().UTC().Unix()
	origMempool, origDefault := mempoolBaseURL, defaultMempoolURLForFailover
	t.Cleanup(func() {
		mempoolBaseURL = origMempool
		defaultMempoolURLForFailover = origDefault
	})

	btcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/blocks":
			fmt.Fprintf(w, `[
				{"height":970600,"timestamp":%d},
				{"height":970599,"timestamp":%d},
				{"height":970598,"timestamp":%d},
				{"height":970597,"timestamp":%d},
				{"height":970596,"timestamp":%d},
				{"height":970595,"timestamp":%d}
			]`, nowSec, nowSec-600, nowSec-1200, nowSec-1800, nowSec-2400, nowSec-3000)
		case "/api/address/" + btcSelf:
			w.Write([]byte(`{"chain_stats":{"funded_txo_sum":260000000,"spent_txo_sum":0},"mempool_stats":{"funded_txo_sum":0,"spent_txo_sum":0}}`))
		case "/api/address/" + btcSelf + "/txs":
			// 3 incoming txs:
			// 1. tx_multi_ofac (block 970600): 0.8 BTC from btcClean + 0.2 BTC from btcOFAC -> must flag counterparty_listed naming btcOFAC!
			// 2. tx_multi_mimic (block 970599): 0.5 BTC from btcClean + 0.1 BTC from btcMimic (lookalike of btcPrior) -> must flag lookalike!
			// 3. tx_prior (block 970590): 1.0 BTC from btcPrior (establishes trustLow on btcPrior)
			fmt.Fprintf(w, `[
				{"txid":"tx_multi_ofac","status":{"confirmed":true,"block_height":970600,"block_time":%d},"vin":[{"sequence":4294967295,"prevout":{"scriptpubkey_address":%q,"value":80000000}},{"sequence":4294967295,"prevout":{"scriptpubkey_address":%q,"value":20000000}}],"vout":[{"scriptpubkey_address":%q,"value":100000000}]},
				{"txid":"tx_multi_mimic","status":{"confirmed":true,"block_height":970599,"block_time":%d},"vin":[{"sequence":4294967295,"prevout":{"scriptpubkey_address":%q,"value":50000000}},{"sequence":4294967295,"prevout":{"scriptpubkey_address":%q,"value":10000000}}],"vout":[{"scriptpubkey_address":%q,"value":60000000}]},
				{"txid":"tx_prior","status":{"confirmed":true,"block_height":970590,"block_time":%d},"vin":[{"sequence":4294967295,"prevout":{"scriptpubkey_address":%q,"value":100000000}}],"vout":[{"scriptpubkey_address":%q,"value":100000000}]}
			]`, nowSec-30, btcClean, btcOFAC, btcSelf,
				nowSec-120, btcClean, btcMimic, btcSelf,
				nowSec-7200, btcPrior, btcSelf)
		default:
			w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(btcSrv.Close)
	mempoolBaseURL = btcSrv.URL
	defaultMempoolURLForFailover = "https://mempool.space"

	h := newTestPaymentAPIHandler(t, nil, nil)
	if err := h.risk.store.replaceList(context.Background(), "ofac", []listEntry{{Address: btcOFAC, Label: "SDN"}}, "h1", time.Now().UTC()); err != nil {
		t.Fatalf("replaceList: %v", err)
	}

	resp := payLive(t, h, "asset=BTC&network=btc&address="+btcSelf)
	if resp.Latest == nil || resp.Latest.TxHash != "tx_multi_ofac" || resp.Latest.Counterparty != btcClean {
		t.Fatalf("Latest = %+v, want tx_multi_ofac with primary Counterparty=%s", resp.Latest, btcClean)
	}

	var ofacAlert, poisonAlert *payAlert
	for i := range resp.Alerts {
		switch resp.Alerts[i].TxHash {
		case "tx_multi_ofac":
			ofacAlert = &resp.Alerts[i]
		case "tx_multi_mimic":
			poisonAlert = &resp.Alerts[i]
		}
	}
	if ofacAlert == nil || ofacAlert.Code != "counterparty_listed" || ofacAlert.Severity != "critical" || ofacAlert.Address != btcOFAC {
		t.Fatalf("tx_multi_ofac alert = %+v, want critical counterparty_listed naming co-input %s", ofacAlert, btcOFAC)
	}
	if poisonAlert == nil || poisonAlert.Code != "poisoning_received" || poisonAlert.Severity != "warning" || !strings.Contains(poisonAlert.Message, btcMimic) {
		t.Fatalf("tx_multi_mimic alert = %+v, want warning poisoning_received naming co-input %s", poisonAlert, btcMimic)
	}
}
