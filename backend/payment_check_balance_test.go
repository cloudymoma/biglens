package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func uintHex32(v uint64) string {
	return "0x" + abiWord(int(v))
}

type testRPCReq struct {
	ID     int               `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

func serveJSONRPCBatchOrSingle(w http.ResponseWriter, r *http.Request, handle func(req testRPCReq) string) {
	b, _ := io.ReadAll(r.Body)
	trimmed := strings.TrimSpace(string(b))
	if strings.HasPrefix(trimmed, "[") {
		var batch []testRPCReq
		_ = json.Unmarshal(b, &batch)
		parts := make([]string, 0, len(batch))
		for _, req := range batch {
			parts = append(parts, handle(req))
		}
		w.Write([]byte("[" + strings.Join(parts, ",") + "]"))
		return
	}
	var req testRPCReq
	_ = json.Unmarshal(b, &req)
	w.Write([]byte(handle(req)))
}

func TestFetchEVMBalancesThreeTags(t *testing.T) {
	const userAddr = "0x1111111111111111111111111111111111111111"
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveJSONRPCBatchOrSingle(w, r, func(req testRPCReq) string {
			var tag string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[len(req.Params)-1], &tag)
			}
			idStr := "1"
			if req.ID > 0 {
				idStr = string(rune('0' + req.ID))
			}
			switch req.Method {
			case "eth_call":
				var callObj struct {
					To   string `json:"to"`
					Data string `json:"data"`
				}
				_ = json.Unmarshal(req.Params[0], &callObj)
				if !strings.HasPrefix(callObj.Data, "0x70a08231") {
					t.Errorf("unexpected calldata %q", callObj.Data)
				}
				switch tag {
				case "finalized":
					return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"` + uintHex32(100_000_000) + `"}`
				case "safe":
					return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"` + uintHex32(150_000_000) + `"}`
				case "latest":
					return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"` + uintHex32(120_000_000) + `"}`
				}
			case "eth_getBalance":
				switch tag {
				case "finalized", "safe":
					return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"0x1bc16d674ec80000"}`
				case "latest":
					return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"0x22b1c8c1227a0000"}`
				}
			}
			return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"0x0"}`
		})
	}))
	defer rpc.Close()

	usdtRows := fetchEVMBalances(context.Background(), []string{rpc.URL}, "USDT", "eth", userAddr)
	if len(usdtRows) != 1 {
		t.Fatalf("eth USDT rows = %+v, want 1 row", usdtRows)
	}
	r0 := usdtRows[0]
	if r0.Error != "" || r0.Label != "USDT" || r0.Tier != tierNative ||
		r0.Finalized != "100" || r0.SafeDelta != "+50" || r0.LatestDelta != "-30" {
		t.Errorf("eth USDT row = %+v, want Finalized=100 SafeDelta=+50 LatestDelta=-30", r0)
	}

	ethRows := fetchEVMBalances(context.Background(), []string{rpc.URL}, "ETH", "eth", userAddr)
	if len(ethRows) != 1 {
		t.Fatalf("eth ETH rows = %+v, want 1 row", ethRows)
	}
	e0 := ethRows[0]
	if e0.Error != "" || e0.Label != "ETH" || e0.Contract != "" || e0.Tier != tierNative ||
		e0.Finalized != "2" || e0.SafeDelta != "0" || e0.LatestDelta != "+0.5" {
		t.Errorf("eth ETH row = %+v, want Finalized=2 SafeDelta=0 LatestDelta=+0.5", e0)
	}
}

func TestFetchEVMBalancesBridgedRow(t *testing.T) {
	const userAddr = "0x1111111111111111111111111111111111111111"
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveJSONRPCBatchOrSingle(w, r, func(req testRPCReq) string {
			idStr := string(rune('0' + max(1, req.ID)))
			if strings.Contains(strings.ToLower(string(req.Params[0])), "0x01bff41798a0bcf287b996046ca68b395dbc1071") {
				return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"` + uintHex32(25_000_000) + `"}`
			}
			return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"` + uintHex32(10_500_000) + `"}`
		})
	}))
	defer rpc.Close()

	rows := fetchEVMBalances(context.Background(), []string{rpc.URL}, "USDT", "op", userAddr)
	if len(rows) != 2 {
		t.Fatalf("op USDT rows = %+v, want 2 rows (native USD₮0 + Bridged USDT)", rows)
	}
	if rows[0].Tier != tierNative || rows[0].Label != "USD₮0" || rows[0].Finalized != "25" {
		t.Errorf("row[0] = %+v, want native USD₮0 = 25", rows[0])
	}
	if rows[1].Tier != tierBridged || rows[1].Label != "Bridged USDT" || rows[1].Finalized != "10.5" {
		t.Errorf("row[1] = %+v, want Bridged USDT = 10.5", rows[1])
	}
}

func TestFetchEVMBalancesBridgedFailureKeepsNativeRow(t *testing.T) {
	const userAddr = "0x1111111111111111111111111111111111111111"
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveJSONRPCBatchOrSingle(w, r, func(req testRPCReq) string {
			idStr := string(rune('0' + max(1, req.ID)))
			if strings.Contains(strings.ToLower(string(req.Params[0])), "0xff970a61a04b1ca14834a43f5de4533ebddb5cc8") {
				return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"0x"}`
			}
			return `{"jsonrpc":"2.0","id":` + idStr + `,"result":"` + uintHex32(80_000_000) + `"}`
		})
	}))
	defer rpc.Close()

	rows := fetchEVMBalances(context.Background(), []string{rpc.URL}, "USDC", "arb", userAddr)
	if len(rows) != 2 {
		t.Fatalf("arb USDC rows = %+v, want 2 rows", rows)
	}
	if rows[0].Error != "" || rows[0].Finalized != "80" {
		t.Errorf("native row = %+v, want Finalized=80 and no error", rows[0])
	}
	if rows[1].Error != "bad_response" || rows[1].Finalized != "" {
		t.Errorf("bridged row = %+v, want Error=bad_response and empty Finalized", rows[1])
	}
}

func TestFetchEVMBalancesRPCFailover(t *testing.T) {
	const userAddr = "0x1111111111111111111111111111111111111111"
	var badCalls atomic.Int32
	badRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer badRPC.Close()

	goodRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(strings.TrimSpace(string(b)), "[") {
			w.Write([]byte(`[{"jsonrpc":"2.0","id":1,"result":"` + uintHex32(42_000_000) + `"},{"jsonrpc":"2.0","id":2,"result":"` + uintHex32(42_000_000) + `"},{"jsonrpc":"2.0","id":3,"result":"` + uintHex32(42_000_000) + `"}]`))
			return
		}
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"` + uintHex32(42_000_000) + `"}`))
	}))
	defer goodRPC.Close()

	rows := fetchEVMBalances(context.Background(), []string{badRPC.URL, goodRPC.URL}, "USDC", "base", userAddr)
	if len(rows) != 1 || rows[0].Error != "" || rows[0].Finalized != "42" {
		t.Fatalf("failover rows = %+v, want Finalized=42 without error", rows)
	}
	if badCalls.Load() != 1 {
		t.Errorf("badRPC HTTP calls = %d, want 1 (single batched triplet POST per row)", badCalls.Load())
	}
}

func TestFetchEVMBalancesBatchedTripletAndWholeRowFailover(t *testing.T) {
	const userAddr = "0x1111111111111111111111111111111111111111"

	t.Run("single_batch_post_per_row_out_of_order_ids", func(t *testing.T) {
		var httpPosts atomic.Int32
		rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpPosts.Add(1)
			b, _ := io.ReadAll(r.Body)
			var batch []struct {
				ID     int               `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(b, &batch); err != nil || len(batch) != 3 {
				t.Errorf("expected 3-item JSON-RPC batch array, got %s (err=%v)", string(b), err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			type respItem struct {
				JSONRPC string `json:"jsonrpc"`
				ID      int    `json:"id"`
				Result  string `json:"result"`
			}
			// Return batch responses in reverse order to verify ID matching (JSON-RPC 2.0 §6).
			out := make([]respItem, 0, 3)
			for i := len(batch) - 1; i >= 0; i-- {
				var tag string
				_ = json.Unmarshal(batch[i].Params[len(batch[i].Params)-1], &tag)
				var hexVal string
				switch tag {
				case "finalized":
					hexVal = uintHex32(100_000_000)
				case "safe":
					hexVal = uintHex32(150_000_000)
				case "latest":
					hexVal = uintHex32(120_000_000)
				}
				out = append(out, respItem{JSONRPC: "2.0", ID: batch[i].ID, Result: hexVal})
			}
			_ = json.NewEncoder(w).Encode(out)
		}))
		defer rpc.Close()

		rows := fetchEVMBalances(context.Background(), []string{rpc.URL}, "USDT", "eth", userAddr)
		if httpPosts.Load() != 1 {
			t.Fatalf("HTTP POSTs for 1 row = %d, want 1", httpPosts.Load())
		}
		if len(rows) != 1 || rows[0].Error != "" || rows[0].Finalized != "100" || rows[0].SafeDelta != "+50" || rows[0].LatestDelta != "-30" {
			t.Fatalf("row = %+v, want Finalized=100 SafeDelta=+50 LatestDelta=-30", rows)
		}
	})

	t.Run("partial_tag_failure_fails_over_whole_row_to_second_rpc", func(t *testing.T) {
		// rpc1 has stale/skewed numbers (999 USDT) and fails ONLY "safe";
		// rpc2 has coherent numbers (finalized=40, safe=50, latest=55).
		// Whole-row failover must discard rpc1's 999 completely so LatestDelta is +5 (55-50), never +949 (999-50)!
		rpc1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			var batch []struct {
				ID     int               `json:"id"`
				Params []json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(b, &batch); err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			var parts []string
			for _, item := range batch {
				var tag string
				_ = json.Unmarshal(item.Params[len(item.Params)-1], &tag)
				if tag == "safe" {
					parts = append(parts, `{"jsonrpc":"2.0","id":`+string(rune('0'+item.ID))+`,"error":{"code":-32000,"message":"safe block unavailable"}}`)
				} else {
					parts = append(parts, `{"jsonrpc":"2.0","id":`+string(rune('0'+item.ID))+`,"result":"`+uintHex32(999_000_000)+`"}`)
				}
			}
			w.Write([]byte("[" + strings.Join(parts, ",") + "]"))
		}))
		defer rpc1.Close()

		rpc2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			var batch []struct {
				ID     int               `json:"id"`
				Params []json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(b, &batch); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var parts []string
			for _, item := range batch {
				var tag string
				_ = json.Unmarshal(item.Params[len(item.Params)-1], &tag)
				var v uint64
				switch tag {
				case "finalized":
					v = 40_000_000
				case "safe":
					v = 50_000_000
				case "latest":
					v = 55_000_000
				}
				parts = append(parts, `{"jsonrpc":"2.0","id":`+string(rune('0'+item.ID))+`,"result":"`+uintHex32(v)+`"}`)
			}
			w.Write([]byte("[" + strings.Join(parts, ",") + "]"))
		}))
		defer rpc2.Close()

		rows := fetchEVMBalances(context.Background(), []string{rpc1.URL, rpc2.URL}, "USDT", "eth", userAddr)
		if len(rows) != 1 || rows[0].Error != "" || rows[0].Finalized != "40" || rows[0].SafeDelta != "+10" || rows[0].LatestDelta != "+5" {
			t.Fatalf("whole-row failover row = %+v, want Finalized=40 SafeDelta=+10 LatestDelta=+5 (never mixing rpc1 and rpc2)", rows)
		}
	})

	t.Run("same_endpoint_fallback_when_gateway_disables_batch_jsonrpc", func(t *testing.T) {
		rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			if strings.HasPrefix(strings.TrimSpace(string(b)), "[") {
				w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"batch requests disabled"}}`))
				return
			}
			var req struct {
				Params []json.RawMessage `json:"params"`
			}
			_ = json.Unmarshal(b, &req)
			var tag string
			_ = json.Unmarshal(req.Params[len(req.Params)-1], &tag)
			switch tag {
			case "finalized":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"` + uintHex32(70_000_000) + `"}`))
			case "safe":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"` + uintHex32(75_000_000) + `"}`))
			case "latest":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"` + uintHex32(80_000_000) + `"}`))
			}
		}))
		defer rpc.Close()

		rows := fetchEVMBalances(context.Background(), []string{rpc.URL}, "USDC", "base", userAddr)
		if len(rows) != 1 || rows[0].Error != "" || rows[0].Finalized != "70" || rows[0].SafeDelta != "+5" || rows[0].LatestDelta != "+5" {
			t.Fatalf("non-batch gateway fallback row = %+v, want Finalized=70 SafeDelta=+5 LatestDelta=+5", rows)
		}
	})
}

func TestFetchTronBalancesInactiveAccount(t *testing.T) {
	const tronAddr = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wallet/getaccount":
			// Activated only in latest block with 15 TRX (15,000,000 sun).
			w.Write([]byte(`{"address":"41a614f803b6fd780986a42c78ec9c7f77e6ded13c","balance":15000000}`))
		case "/walletsolidity/getaccount":
			// Unactivated at solidified block: TronGrid returns {} without "balance".
			w.Write([]byte(`{}`))
		case "/wallet/triggerconstantcontract":
			w.Write([]byte(`{"result":{"result":true},"constant_result":["` + abiWord(75_000_000) + `"]}`))
		case "/walletsolidity/triggerconstantcontract":
			w.Write([]byte(`{"result":{"result":true},"constant_result":["` + abiWord(50_000_000) + `"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	orig := tronGridBaseURL
	tronGridBaseURL = srv.URL
	defer func() { tronGridBaseURL = orig }()

	trxRows := fetchTronBalances(context.Background(), "TRX", tronAddr)
	if len(trxRows) != 1 {
		t.Fatalf("TRX rows = %+v, want 1 row", trxRows)
	}
	if trxRows[0].Error != "" || trxRows[0].Finalized != "0" || trxRows[0].SafeDelta != "" || trxRows[0].LatestDelta != "+15" {
		t.Errorf("TRX row = %+v, want Finalized=0 SafeDelta='' LatestDelta=+15", trxRows[0])
	}

	usdtRows := fetchTronBalances(context.Background(), "USDT", tronAddr)
	if len(usdtRows) != 1 {
		t.Fatalf("TRON USDT rows = %+v, want 1 row", usdtRows)
	}
	if usdtRows[0].Error != "" || usdtRows[0].Finalized != "50" || usdtRows[0].SafeDelta != "" || usdtRows[0].LatestDelta != "+25" {
		t.Errorf("TRON USDT row = %+v, want Finalized=50 SafeDelta='' LatestDelta=+25", usdtRows[0])
	}
}

func TestFetchTronBalancesRejectsHTTP200ErrorObjects(t *testing.T) {
	const tronAddr = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	origLim := tronGridLimiter
	tronGridLimiter = rateLimiterUnlimited()
	t.Cleanup(func() { tronGridLimiter = origLim })

	for name, body := range map[string]string{
		"java_exception_Error": `{"Error":"class org.tron.core.exception.BadItemException : invalid address"}`,
		"server_busy_code":     `{"code":"SERVER_BUSY","message":"Server busy, please try later"}`,
		"v1_success_false":     `{"success":false,"statusCode":500,"error":"Internal error"}`,
		"rate_limit_200":       `{"success":false,"statusCode":429,"error":"Exceed the user daily usage"}`,
		"unexpected_object":    `{"result":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(body))
			}))
			defer srv.Close()

			orig := tronGridBaseURL
			tronGridBaseURL = srv.URL
			defer func() { tronGridBaseURL = orig }()

			rows := fetchTronBalances(context.Background(), "TRX", tronAddr)
			if len(rows) != 1 || rows[0].Error == "" || rows[0].Finalized != "" {
				t.Fatalf("HTTP 200 error payload %s produced TRX row = %+v, want loud Error and empty Finalized (never 0 TRX)", body, rows)
			}
		})
	}
}

func TestFetchBalancesAllRowsFail(t *testing.T) {
	const userAddr = "0x1111111111111111111111111111111111111111"
	badRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer badRPC.Close()

	rows := fetchEVMBalances(context.Background(), []string{badRPC.URL}, "USDT", "op", userAddr)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want 2 rows", rows)
	}
	for i, r := range rows {
		if r.Error != "rate_limited" || r.Finalized != "" {
			t.Errorf("row[%d] = %+v, want Error=rate_limited and empty Finalized", i, r)
		}
	}
}

func TestFetchBTCBalancesThreeTiers(t *testing.T) {
	const btcAddr = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	origMempool, origDefault := mempoolBaseURL, defaultMempoolURLForFailover
	defer func() {
		mempoolBaseURL = origMempool
		defaultMempoolURLForFailover = origDefault
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/address/" + btcAddr:
			// Confirmed net = 250_000_000 - 50_000_000 = 200_000_000 sats (2.0 BTC).
			// Mempool net = 0 - 10_000_000 = -10_000_000 sats (-0.1 BTC).
			w.Write([]byte(`{
				"chain_stats":{"funded_txo_sum":250000000,"spent_txo_sum":50000000},
				"mempool_stats":{"funded_txo_sum":0,"spent_txo_sum":10000000}
			}`))
		case "/api/address/" + btcAddr + "/txs":
			// 1 tx at height 970598 (3 conf, > Finalized 970595): +50_000_000 sats (0.5 BTC),
			// 1 tx at height 970590 (>=6 conf, <= Finalized 970595): +150_000_000 sats (1.5 BTC).
			w.Write([]byte(`[
				{"txid":"tx_safe","status":{"confirmed":true,"block_height":970598},"vin":[],"vout":[{"scriptpubkey_address":"` + btcAddr + `","value":50000000}]},
				{"txid":"tx_fin","status":{"confirmed":true,"block_height":970590},"vin":[],"vout":[{"scriptpubkey_address":"` + btcAddr + `","value":150000000}]}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	mempoolBaseURL = srv.URL
	defaultMempoolURLForFailover = "https://mempool.space"

	rows := fetchBTCBalances(context.Background(), btcAddr, payHeads{Latest: 970600, Safe: 970598, Finalized: 970595})
	if len(rows) != 1 {
		t.Fatalf("btc rows = %+v, want 1 row", rows)
	}
	got := rows[0]
	if got.Error != "" || got.Tier != tierNative || got.Finalized != "1.5" || got.SafeDelta != "+0.5" || got.LatestDelta != "-0.1" {
		t.Fatalf("btc balance row = %+v, want Finalized=1.5 SafeDelta=+0.5 LatestDelta=-0.1", got)
	}
}

func TestFetchBTCBalancesPaginatesAndFailsLoudAboveCap(t *testing.T) {
	const btcAddr = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	origMempool, origDefault := mempoolBaseURL, defaultMempoolURLForFailover
	defer func() {
		mempoolBaseURL = origMempool
		defaultMempoolURLForFailover = origDefault
	}()

	// All 4 pages return txs with block_height 970599 > Finalized 970595 (never crossing Finalized).
	var chainCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/address/"+btcAddr:
			w.Write([]byte(`{
				"chain_stats":{"funded_txo_sum":500000000,"spent_txo_sum":0},
				"mempool_stats":{"funded_txo_sum":0,"spent_txo_sum":0}
			}`))
		case strings.HasPrefix(r.URL.Path, "/api/address/"+btcAddr+"/txs"):
			n := chainCalls.Add(1)
			txid := "tx_page_" + string(rune('0'+n))
			w.Write([]byte(`[{"txid":"` + txid + `","status":{"confirmed":true,"block_height":970599},"vin":[],"vout":[{"scriptpubkey_address":"` + btcAddr + `","value":10000000}]}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	mempoolBaseURL = srv.URL
	defaultMempoolURLForFailover = "https://mempool.space"

	rows := fetchBTCBalances(context.Background(), btcAddr, payHeads{Latest: 970600, Safe: 970598, Finalized: 970595})
	if len(rows) != 1 || rows[0].Error != "unavailable" || rows[0].Finalized != "" {
		t.Fatalf("expected fail-loud row.Error=unavailable (B4), got %+v", rows)
	}
	if chainCalls.Load() != 4 {
		t.Errorf("tx page calls = %d, want 4 (payBTCBalanceMaxPages)", chainCalls.Load())
	}
}

func TestFetchSolanaBalancesNativeAndSPL(t *testing.T) {
	const solAddr = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		var cfg map[string]string
		_ = json.Unmarshal(req.Params[len(req.Params)-1], &cfg)

		switch req.Method {
		case "getBalance":
			switch cfg["commitment"] {
			case "finalized":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454804650},"value":1000000000}}`)) // 1.0 SOL
			case "confirmed":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454804680},"value":1500000000}}`)) // 1.5 SOL (+0.5)
			case "processed":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454804685},"value":1400000000}}`)) // 1.4 SOL (-0.1)
			}
		case "getAccountInfo":
			switch cfg["commitment"] {
			case "finalized":
				// Uninitialized ATA at finalized -> 0 USDC
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454804650},"value":null}}`))
			case "confirmed":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454804680},"value":{"data":{"parsed":{"info":{"tokenAmount":{"amount":"25000000","decimals":6}}}}}}}`))
			case "processed":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454804685},"value":{"data":{"parsed":{"info":{"tokenAmount":{"amount":"30500000","decimals":6}}}}}}}`))
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	solRows := fetchSolanaBalances(context.Background(), []string{srv.URL}, "SOL", solAddr)
	if len(solRows) != 1 || solRows[0].Error != "" || solRows[0].Tier != tierNative ||
		solRows[0].Finalized != "1" || solRows[0].SafeDelta != "+0.5" || solRows[0].LatestDelta != "-0.1" {
		t.Fatalf("SOL balance row = %+v, want Finalized=1 SafeDelta=+0.5 LatestDelta=-0.1", solRows)
	}

	usdcRows := fetchSolanaBalances(context.Background(), []string{srv.URL}, "USDC", solAddr)
	if len(usdcRows) != 1 || usdcRows[0].Error != "" || usdcRows[0].Tier != tierNative ||
		usdcRows[0].Finalized != "0" || usdcRows[0].SafeDelta != "+25" || usdcRows[0].LatestDelta != "+5.5" {
		t.Fatalf("Solana USDC balance row = %+v, want Finalized=0 SafeDelta=+25 LatestDelta=+5.5", usdcRows)
	}
}

func TestFetchSolanaBalancesUninitializedATADustedWithSOL(t *testing.T) {
	const solAddr = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// System-Program account holding lamports dust before SPL ATA initialization:
		// jsonParsed returns `"data": ["", "base64"]` (array, not parsed object).
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454804685},"value":{"data":["","base64"],"executable":false,"lamports":890880,"owner":"11111111111111111111111111111111"}}}`))
	}))
	defer srv.Close()

	rows := fetchSolanaBalances(context.Background(), []string{srv.URL}, "USDC", solAddr)
	if len(rows) != 1 || rows[0].Error != "" || rows[0].Finalized != "0" || rows[0].SafeDelta != "0" || rows[0].LatestDelta != "0" {
		t.Fatalf("SOL-dusted uninitialized ATA balance = %+v, want Finalized=0 with no error", rows)
	}
}
