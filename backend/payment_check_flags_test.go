package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	flagTestEVMReal   = "0x123400000000000000000000000000000000abcd"
	flagTestEVMMimic  = "0x123499999999999999999999999999999999abcd"
	flagTestEVMOther  = "0x9999000000000000000000000000000000001111"
	flagTestTronReal  = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	flagTestTronMimic = "TR7NH1111111111111111111111111Lj6t"
)

func TestFlagZeroValuePoisoningIsWarning(t *testing.T) {
	txs := []payTx{
		// Newer: 0-value transfer from lookalike
		{
			TxHash:       "0x03",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:02:00Z",
			Amount:       "0",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        102,
		},
		// Middle: 0-value transfer from unrelated stranger (negative case: zero_value only, not lookalike)
		{
			TxHash:       "0x02",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "0",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMOther,
			Block:        101,
		},
		// Older: real incoming from trusted counterparty
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "500",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
		},
	}

	applyFlags(txs, "USDT", familyEVM)

	if !slices.Contains(txs[0].Flags, "zero_value") || !slices.Contains(txs[0].Flags, "lookalike") {
		t.Fatalf("txs[0] (mimic 0-value) flags = %v, want [zero_value lookalike]", txs[0].Flags)
	}
	if !slices.Equal(txs[1].Flags, []string{"zero_value"}) {
		t.Fatalf("txs[1] (stranger 0-value) flags = %v, want [zero_value]", txs[1].Flags)
	}
	if len(txs[2].Flags) != 0 {
		t.Fatalf("txs[2] (real incoming) flags = %v, want empty", txs[2].Flags)
	}
}

func TestFlagForgedZeroValueOutgoingIsPoisoning(t *testing.T) {
	txs := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
		},
		// Forged transferFrom(user, lookalike, 0) appears as outgoing 0-value
		{
			TxHash:       "0x02",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "0",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        101,
		},
	}

	applyFlags(txs, "USDT", familyEVM)

	if !slices.Contains(txs[1].Flags, "zero_value") || !slices.Contains(txs[1].Flags, "lookalike") {
		t.Fatalf("forged 0-value outgoing flags = %v, want zero_value + lookalike", txs[1].Flags)
	}
	if slices.Contains(txs[1].Flags, "sent_to_lookalike") {
		t.Fatalf("forged 0-value outgoing must NOT be flagged sent_to_lookalike: %v", txs[1].Flags)
	}
}

func TestFlagForgedCounterfeitOutgoingIsPoisoning(t *testing.T) {
	txs := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
		},
		// Fake token contract emits Transfer(user, mimic, 50000) without user signature
		{
			TxHash:       "0x02",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "50000",
			TokenTier:    tierCounterfeit,
			Counterparty: flagTestEVMMimic,
			Block:        101,
		},
		// Subsequent real payment to flagTestEVMReal must not think flagTestEVMMimic was trusted
		{
			TxHash:       "0x03",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:02:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        102,
		},
	}

	applyFlags(txs, "USDT", familyEVM)

	if !slices.Contains(txs[1].Flags, "counterfeit_token") || !slices.Contains(txs[1].Flags, "lookalike") {
		t.Fatalf("forged counterfeit outgoing flags = %v, want counterfeit_token + lookalike", txs[1].Flags)
	}
	if slices.Contains(txs[1].Flags, "sent_to_lookalike") {
		t.Fatalf("forged counterfeit outgoing must NOT have sent_to_lookalike: %v", txs[1].Flags)
	}
	if len(txs[2].Flags) != 0 {
		t.Fatalf("subsequent genuine outgoing to real counterparty flags = %v, want empty", txs[2].Flags)
	}
}

func TestFlagDustFromLookalikeIsPoisoning(t *testing.T) {
	txs := []payTx{
		{
			TxHash:       "tx1",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "250",
			TokenTier:    tierNative,
			Counterparty: flagTestTronReal,
			Block:        100,
		},
		{
			TxHash:       "tx2",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "0.001",
			TokenTier:    tierNative,
			Counterparty: flagTestTronMimic,
			Block:        101,
		},
	}

	applyFlags(txs, "USDT", familyTron)

	if !slices.Contains(txs[1].Flags, "dust") || !slices.Contains(txs[1].Flags, "lookalike") {
		t.Fatalf("dust from lookalike flags = %v, want [dust lookalike]", txs[1].Flags)
	}
}

func TestFlagDustFromStrangerIsInfoOnly(t *testing.T) {
	stranger := "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
	strangerMimic := "T9yD1999999999999999999999999xuWwb"
	txs := []payTx{
		{
			TxHash:       "tx1",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "0.5",
			TokenTier:    tierNative,
			Counterparty: stranger,
			Block:        100,
		},
		// Dust sender must not enter trust set, so a later lookalike of the dust sender is not flagged lookalike
		{
			TxHash:       "tx2",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "10",
			TokenTier:    tierNative,
			Counterparty: strangerMimic,
			Block:        101,
		},
	}

	applyFlags(txs, "USDT", familyTron)

	if !slices.Equal(txs[0].Flags, []string{"dust"}) {
		t.Fatalf("dust from stranger flags = %v, want [dust]", txs[0].Flags)
	}
	if len(txs[1].Flags) != 0 {
		t.Fatalf("later transfer after dust stranger flags = %v, want empty", txs[1].Flags)
	}
}

func TestFlagLookalikeIgnoresCounterfeitAsRealCounterparty(t *testing.T) {
	txs := []payTx{
		// Attacker sends counterfeit token first, before real counterparty appears
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "1000",
			TokenTier:    tierCounterfeit,
			Counterparty: flagTestEVMMimic,
			Block:        100,
		},
		// Real customer with same 4+4 sends genuine USDT later
		{
			TxHash:       "0x02",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "500",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        101,
		},
	}

	applyFlags(txs, "USDT", familyEVM)

	if !slices.Equal(txs[0].Flags, []string{"counterfeit_token"}) {
		t.Fatalf("counterfeit tx flags = %v, want [counterfeit_token]", txs[0].Flags)
	}
	if len(txs[1].Flags) != 0 {
		t.Fatalf("real counterparty after counterfeit must not be flagged lookalike, got %v", txs[1].Flags)
	}
}

func TestFlagOneUSDTFromLookalikeDoesNotPoisonTrust(t *testing.T) {
	// Review P0-2 scenario:
	// 1. Real customer A sends 100 USDT
	// 2. Lookalike A' sends 1.00 USDT (non-dust, attempting to enter trust set)
	// 3. User pays real customer A 100 USDT
	txs := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
		},
		{
			TxHash:       "0x02",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "1.00",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        101,
		},
		{
			TxHash:       "0x03",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:02:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        102,
		},
	}

	applyFlags(txs, "USDT", familyEVM)

	if len(txs[0].Flags) != 0 {
		t.Fatalf("real customer A inbound flags = %v, want empty", txs[0].Flags)
	}
	if !slices.Equal(txs[1].Flags, []string{"lookalike"}) {
		t.Fatalf("lookalike A' 1.00 USDT inbound flags = %v, want [lookalike]", txs[1].Flags)
	}
	if len(txs[2].Flags) != 0 {
		t.Fatalf("user payment to real customer A flags = %v, want empty (trust must not be poisoned)", txs[2].Flags)
	}
}

func TestFlagOutgoingRecipientOutranksInboundSender(t *testing.T) {
	// A' first appears as inbound after low-trust A (so A' is flagged lookalike and tainted),
	// then user actively sends genuine funds to A' -> A' upgrades to trustHigh,
	// preserving earlier flags on A' and adding no new flags on subsequent A' transactions.
	txs := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "10",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
		},
		{
			TxHash:       "0x02",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "50",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        101,
		},
		{
			TxHash:       "0x03",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:02:00Z",
			Amount:       "200",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        102,
		},
		{
			TxHash:       "0x04",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:03:00Z",
			Amount:       "300",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        103,
		},
		{
			TxHash:       "0x05",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:04:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        104,
		},
	}

	applyFlags(txs, "USDT", familyEVM)

	if !slices.Contains(txs[1].Flags, "lookalike") {
		t.Fatalf("earlier inbound from A' must keep lookalike flag, got %v", txs[1].Flags)
	}
	if len(txs[3].Flags) != 0 {
		t.Fatalf("subsequent inbound from high-trust A' must have no flags, got %v", txs[3].Flags)
	}
	if len(txs[4].Flags) != 0 {
		t.Fatalf("subsequent outbound to high-trust A' must have no flags, got %v", txs[4].Flags)
	}
}

func TestFlagSentToLookalikeOnlyComparesEarlierCounterparties(t *testing.T) {
	// Case 1: Outgoing to A' BEFORE A ever appears -> NOT flagged sent_to_lookalike.
	earlyOut := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        100,
		},
		{
			TxHash:       "0x02",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        101,
		},
	}
	applyFlags(earlyOut, "USDT", familyEVM)
	if len(earlyOut[0].Flags) != 0 {
		t.Fatalf("outgoing before lookalike counterparty appeared must have no flags, got %v", earlyOut[0].Flags)
	}

	// Case 2: Outgoing to A' AFTER A is already in trust -> flagged sent_to_lookalike.
	lateOut := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
		},
		{
			TxHash:       "0x02",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        101,
		},
	}
	applyFlags(lateOut, "USDT", familyEVM)
	if !slices.Equal(lateOut[1].Flags, []string{"sent_to_lookalike"}) {
		t.Fatalf("outgoing to lookalike after real counterparty flags = %v, want [sent_to_lookalike]", lateOut[1].Flags)
	}
}

func TestFlagScanIsChronologicalRegardlessOfInputOrder(t *testing.T) {
	asc := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
		},
		{
			TxHash:       "0x02",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "0",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        101,
		},
		{
			TxHash:       "0x03",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:02:00Z",
			Amount:       "50",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        102,
		},
	}
	desc := []payTx{asc[2], asc[1], asc[0]}

	applyFlags(asc, "USDT", familyEVM)
	applyFlags(desc, "USDT", familyEVM)

	// Input slice order must not be mutated.
	if desc[0].TxHash != "0x03" || desc[1].TxHash != "0x02" || desc[2].TxHash != "0x01" {
		t.Fatalf("applyFlags reordered input slice: %+v", desc)
	}
	for i := range asc {
		gotDesc := desc[len(desc)-1-i].Flags
		if !slices.Equal(asc[i].Flags, gotDesc) {
			t.Fatalf("tx %s flags differ between asc (%v) and desc (%v)", asc[i].TxHash, asc[i].Flags, gotDesc)
		}
	}
}

func TestFlagFailedOutgoing(t *testing.T) {
	txs := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
			Failed:       true,
		},
		// Failed outgoing recipient must NOT enter trust set
		{
			TxHash:       "0x02",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        101,
		},
	}

	applyFlags(txs, "USDT", familyEVM)

	if !slices.Equal(txs[0].Flags, []string{"failed"}) {
		t.Fatalf("failed outgoing flags = %v, want [failed]", txs[0].Flags)
	}
	if len(txs[1].Flags) != 0 {
		t.Fatalf("recipient of failed outgoing must not enter trust, got flags %v on later tx", txs[1].Flags)
	}
}

func TestLookalikeTronCaseSensitive(t *testing.T) {
	if !lookalike(flagTestTronReal, flagTestTronMimic, familyTron) {
		t.Fatalf("expected TRON lookalike match between %s and %s", flagTestTronReal, flagTestTronMimic)
	}
	// Same address is not a lookalike of itself
	if lookalike(flagTestTronReal, flagTestTronReal, familyTron) {
		t.Fatalf("identical TRON address must not be lookalike")
	}
	// Differing case in first 4 chars after 'T' must NOT match on TRON
	diffCase := "Tr7nh1111111111111111111111111Lj6t"
	if lookalike(flagTestTronReal, diffCase, familyTron) {
		t.Fatalf("case-different TRON prefix %s vs %s must not match", flagTestTronReal, diffCase)
	}
}

func TestLookalikeEVMCaseInsensitive(t *testing.T) {
	upperMimic := "0x123499999999999999999999999999999999ABCD"
	if !lookalike(flagTestEVMReal, upperMimic, familyEVM) {
		t.Fatalf("expected EVM case-insensitive lookalike match between %s and %s", flagTestEVMReal, upperMimic)
	}
	// Identical address with different hex casing must NOT be a lookalike of itself
	upperReal := "0x123400000000000000000000000000000000ABCD"
	if lookalike(flagTestEVMReal, upperReal, familyEVM) {
		t.Fatalf("same EVM address in different case must not be lookalike")
	}
}

func TestNormalizeMimicSymbol(t *testing.T) {
	usdtCases := []string{
		"USD₮0",
		"USD\u0422", // Cyrillic Т
		"U S D T",
		"US\u200bDT",
		"usdt.e",
	}
	for _, in := range usdtCases {
		if got := normalizeMimicSymbol(in); got != "USDT" {
			t.Errorf("normalizeMimicSymbol(%q) = %q, want USDT", in, got)
		}
	}

	usdcCases := []string{
		"USDC.e",
		"\ufeffUSDC",
		"ＵＳＤＣ0",
		"U\u206fS\u206fD\ua4da", // U+206F format char + Lisu Letter Ca (ꓚ)
	}
	for _, in := range usdcCases {
		if got := normalizeMimicSymbol(in); got != "USDC" {
			t.Errorf("normalizeMimicSymbol(%q) = %q, want USDC", in, got)
		}
	}

	nonMatching := []string{"USDTX", "USDS", "DAI", "WETH"}
	for _, in := range nonMatching {
		got := normalizeMimicSymbol(in)
		if got == "USDT" || got == "USDC" {
			t.Errorf("normalizeMimicSymbol(%q) = %q, must not match USDT/USDC", in, got)
		}
	}
}

type queryCountingConnector struct {
	dsn           string
	drv           driver.Driver
	listCalls     *atomic.Int32
	lastFakeQuery *atomic.Value
}

func (c *queryCountingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &queryCountingConn{Conn: conn, listCalls: c.listCalls, lastFakeQuery: c.lastFakeQuery}, nil
}

func (c *queryCountingConnector) Driver() driver.Driver { return c.drv }

type queryCountingConn struct {
	driver.Conn
	listCalls     *atomic.Int32
	lastFakeQuery *atomic.Value
}

func (c *queryCountingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.listCalls != nil && strings.Contains(query, "FROM list_entries") {
		c.listCalls.Add(1)
	}
	if c.lastFakeQuery != nil && strings.Contains(query, "FROM scam_fake_tokens") && !strings.Contains(query, "creator !=") {
		c.lastFakeQuery.Store(query)
	}
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	//nolint:staticcheck
	return c.Conn.(driver.Queryer).Query(query, vals)
}

func TestApplyLocalHits(t *testing.T) {
	ctx := context.Background()
	store := newTestRiskStore(t)

	const (
		addrOFAC     = "0x1111111111111111111111111111111111111111"
		addrFrozen   = "0x2222222222222222222222222222222222222222"
		addrUnfrozen = "0x3333333333333333333333333333333333333333"
		addrClean    = "0x4444444444444444444444444444444444444444"
	)

	if err := store.replaceList(ctx, "ofac", []listEntry{{Address: addrOFAC, Label: "SDN"}}, "h1", time.Now()); err != nil {
		t.Fatalf("replaceList: %v", err)
	}
	if err := store.insertStablecoinEvents(ctx, []stablecoinEvent{
		{TxHash: "0xf1", LogIndex: 0, Token: "USDT", Action: "freeze", Address: addrFrozen, BlockNumber: 10, BlockTime: "2026-10-01T00:00:00Z"},
		{TxHash: "0xf2", LogIndex: 0, Token: "USDC", Action: "freeze", Address: addrUnfrozen, BlockNumber: 11, BlockTime: "2026-10-01T00:00:00Z"},
		{TxHash: "0xf3", LogIndex: 1, Token: "USDC", Action: "unfreeze", Address: addrUnfrozen, BlockNumber: 12, BlockTime: "2026-10-02T00:00:00Z"},
	}, "2026-10-01", "2026-10-05", time.Now()); err != nil {
		t.Fatalf("insertStablecoinEvents: %v", err)
	}

	// Wrap store.db with queryCountingConnector to assert a single batch query against list_entries.
	var listCalls atomic.Int32
	dsn := "file:" + filepath.Join(t.TempDir(), "count.db") + "?_pragma=journal_mode(WAL)"
	countingDB := sql.OpenDB(&queryCountingConnector{
		dsn:       dsn,
		drv:       store.db.Driver(),
		listCalls: &listCalls,
	})
	defer countingDB.Close()
	if _, err := countingDB.Exec(riskSchema); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	countingStore := &riskStore{db: countingDB}
	if err := countingStore.replaceList(ctx, "ofac", []listEntry{{Address: addrOFAC, Label: "SDN"}}, "h1", time.Now()); err != nil {
		t.Fatalf("replaceList countingStore: %v", err)
	}
	if err := countingStore.insertStablecoinEvents(ctx, []stablecoinEvent{
		{TxHash: "0xf1", LogIndex: 0, Token: "USDT", Action: "freeze", Address: addrFrozen, BlockNumber: 10, BlockTime: "2026-10-01T00:00:00Z"},
		{TxHash: "0xf2", LogIndex: 0, Token: "USDC", Action: "freeze", Address: addrUnfrozen, BlockNumber: 11, BlockTime: "2026-10-01T00:00:00Z"},
		{TxHash: "0xf3", LogIndex: 1, Token: "USDC", Action: "unfreeze", Address: addrUnfrozen, BlockNumber: 12, BlockTime: "2026-10-02T00:00:00Z"},
	}, "2026-10-01", "2026-10-05", time.Now()); err != nil {
		t.Fatalf("insertStablecoinEvents countingStore: %v", err)
	}

	listCalls.Store(0)
	txs := []payTx{
		{TxHash: "0x1", Counterparty: addrOFAC, Flags: []string{}},
		{TxHash: "0x2", Counterparty: addrOFAC, Flags: []string{}}, // duplicate counterparty
		{TxHash: "0x3", Counterparty: addrFrozen, Flags: []string{}},
		{TxHash: "0x4", Counterparty: addrUnfrozen, Flags: []string{}},
		{TxHash: "0x5", Counterparty: addrClean, Flags: []string{}},
	}

	if err := applyLocalHits(ctx, countingStore, "eth", txs); err != nil {
		t.Fatalf("applyLocalHits(eth): %v", err)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("list_entries queries = %d, want 1 batch query", got)
	}

	// OFAC hit on both txs[0] and txs[1]
	for _, i := range []int{0, 1} {
		if !slices.Contains(txs[i].Flags, "counterparty_listed") || !reflect.DeepEqual(txs[i].CounterpartyHits, []string{"ofac"}) {
			t.Fatalf("txs[%d] = flags %v hits %v, want counterparty_listed + [ofac]", i, txs[i].Flags, txs[i].CounterpartyHits)
		}
	}
	// Currently frozen hit on txs[2]
	if !slices.Contains(txs[2].Flags, "counterparty_listed") || !reflect.DeepEqual(txs[2].CounterpartyHits, []string{"stablecoin"}) {
		t.Fatalf("txs[2] (frozen) = flags %v hits %v, want counterparty_listed + [stablecoin]", txs[2].Flags, txs[2].CounterpartyHits)
	}
	// Unfrozen must NOT be hit
	if slices.Contains(txs[3].Flags, "counterparty_listed") || len(txs[3].CounterpartyHits) != 0 {
		t.Fatalf("txs[3] (unfrozen) = flags %v hits %v, want no hit", txs[3].Flags, txs[3].CounterpartyHits)
	}
	// Clean must NOT be hit
	if slices.Contains(txs[4].Flags, "counterparty_listed") || len(txs[4].CounterpartyHits) != 0 {
		t.Fatalf("txs[4] (clean) = flags %v hits %v, want no hit", txs[4].Flags, txs[4].CounterpartyHits)
	}

	// Nil store: returns error and does not add flags
	nilTxs := []payTx{{TxHash: "0x1", Counterparty: addrOFAC, Flags: []string{}}}
	if err := applyLocalHits(ctx, nil, "eth", nilTxs); err == nil {
		t.Fatalf("applyLocalHits(nil store) expected error, got nil")
	}
	if len(nilTxs[0].Flags) != 0 || len(nilTxs[0].CounterpartyHits) != 0 {
		t.Fatalf("nil store must not tag txs, got %+v", nilTxs[0])
	}
}

func TestFlagLookalikeKnownIncomingIsWarning(t *testing.T) {
	ctx := context.Background()
	store := newTestRiskStore(t)

	if err := store.upsertLookalikes(ctx, "eth", []lookalikeRow{{
		Lookalike: flagTestEVMMimic,
		Imitated:  flagTestEVMReal,
		Hits:      5,
		Victims:   3,
	}}, "2026-10-06"); err != nil {
		t.Fatalf("upsertLookalikes: %v", err)
	}

	// Incoming transfer from a known poisoner (even without any earlier counterparty in the 7-day window)
	txs := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "0",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        100,
		},
	}

	if err := applyLocalHits(ctx, store, "eth", txs); err != nil {
		t.Fatalf("applyLocalHits: %v", err)
	}
	applyFlags(txs, "USDT", familyEVM)

	if !slices.Contains(txs[0].Flags, "lookalike_known") {
		t.Fatalf("incoming from known poisoner flags = %v, want lookalike_known", txs[0].Flags)
	}
	if slices.Contains(txs[0].Flags, "sent_to_lookalike") {
		t.Fatalf("incoming from known poisoner must NOT be flagged sent_to_lookalike: %v", txs[0].Flags)
	}
	if slices.Contains(txs[0].Flags, "counterparty_listed") {
		t.Fatalf("scam_lookalikes hit must NOT add critical counterparty_listed flag: %v", txs[0].Flags)
	}
	if !reflect.DeepEqual(txs[0].CounterpartyHits, []string{"scam_lookalikes"}) {
		t.Fatalf("CounterpartyHits = %v, want [scam_lookalikes]", txs[0].CounterpartyHits)
	}
}

func TestFlagRealOutgoingToKnownPoisonerIsCritical(t *testing.T) {
	ctx := context.Background()
	store := newTestRiskStore(t)

	if err := store.upsertLookalikes(ctx, "eth", []lookalikeRow{{
		Lookalike: flagTestEVMMimic,
		Imitated:  flagTestEVMReal,
		Hits:      12,
		Victims:   4,
	}}, "2026-10-06"); err != nil {
		t.Fatalf("upsertLookalikes: %v", err)
	}

	txs := []payTx{
		// 1. Forged 0-value outgoing to known poisoner: warning only (not signed by user)
		{
			TxHash:       "0xforged0",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "0",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        100,
		},
		// 2. Real positive outgoing to known poisoner (even without real counterparty in 7d window): critical sent_to_lookalike + lookalike_known
		{
			TxHash:       "0xrealout",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "250",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        101,
		},
	}

	if err := applyLocalHits(ctx, store, "eth", txs); err != nil {
		t.Fatalf("applyLocalHits: %v", err)
	}
	applyFlags(txs, "USDT", familyEVM)

	if !slices.Contains(txs[0].Flags, "lookalike_known") || slices.Contains(txs[0].Flags, "sent_to_lookalike") {
		t.Fatalf("forged 0-value outgoing to known poisoner flags = %v, want lookalike_known without sent_to_lookalike", txs[0].Flags)
	}
	if !slices.Contains(txs[1].Flags, "lookalike_known") || !slices.Contains(txs[1].Flags, "sent_to_lookalike") {
		t.Fatalf("real outgoing to known poisoner flags = %v, want both lookalike_known and sent_to_lookalike", txs[1].Flags)
	}
}

func TestLookalikeKnownNeverEntersTrust(t *testing.T) {
	ctx := context.Background()
	store := newTestRiskStore(t)

	if err := store.upsertLookalikes(ctx, "eth", []lookalikeRow{{
		Lookalike: flagTestEVMMimic,
		Imitated:  flagTestEVMReal,
		Hits:      8,
		Victims:   2,
	}}, "2026-10-06"); err != nil {
		t.Fatalf("upsertLookalikes: %v", err)
	}

	// Known poisoner sends 100 USDT first (non-dust!), then user interacts with the real counterparty.
	// Because the known poisoner is pre-tainted before applyFlags, it must never enter trust,
	// so the real counterparty must NOT be flagged lookalike or sent_to_lookalike.
	txs := []payTx{
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        100,
		},
		{
			TxHash:       "0x02",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "500",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        101,
		},
		{
			TxHash:       "0x03",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:02:00Z",
			Amount:       "500",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        102,
		},
	}

	if err := applyLocalHits(ctx, store, "eth", txs); err != nil {
		t.Fatalf("applyLocalHits: %v", err)
	}
	applyFlags(txs, "USDT", familyEVM)

	if !slices.Equal(txs[0].Flags, []string{"lookalike_known"}) {
		t.Fatalf("known poisoner 100 USDT inbound flags = %v, want [lookalike_known]", txs[0].Flags)
	}
	if len(txs[1].Flags) != 0 {
		t.Fatalf("real counterparty inbound after known poisoner flags = %v, want empty", txs[1].Flags)
	}
	if len(txs[2].Flags) != 0 {
		t.Fatalf("real counterparty outbound after known poisoner flags = %v, want empty", txs[2].Flags)
	}
}

func TestFakeTokenSetRetiersOtherToCounterfeitOnEthOnly(t *testing.T) {
	ctx := context.Background()
	store := newTestRiskStore(t)

	const fakeContract = "0xdeadbeef0000000000000000000000000000cafe"
	if err := store.upsertFakeTokens(ctx, "eth", []fakeTokenRow{{
		Contract:   fakeContract,
		Symbol:     "TETHER_BONUS",
		Transfers:  100,
		Recipients: 80,
		FirstSeen:  "2026-10-05",
		LastSeen:   "2026-10-06",
	}}); err != nil {
		t.Fatalf("upsertFakeTokens: %v", err)
	}

	// 1. On Ethereum: tierOther row with contract in scam_fake_tokens becomes tierCounterfeit and gets counterfeit_token flag.
	ethTxs := []payTx{
		{
			TxHash:        "0xeth1",
			Direction:     "in",
			Timestamp:     "2026-10-06T12:00:00Z",
			Amount:        "1000",
			Symbol:        "TETHER_BONUS",
			TokenContract: fakeContract,
			TokenTier:     tierOther,
			Counterparty:  flagTestEVMOther,
			Block:         100,
		},
	}
	if err := applyLocalHits(ctx, store, "eth", ethTxs); err != nil {
		t.Fatalf("applyLocalHits(eth): %v", err)
	}
	applyFlags(ethTxs, "USDT", familyEVM)
	if ethTxs[0].TokenTier != tierCounterfeit {
		t.Fatalf("eth TokenTier = %q, want %q", ethTxs[0].TokenTier, tierCounterfeit)
	}
	if !slices.Contains(ethTxs[0].Flags, "counterfeit_token") {
		t.Fatalf("eth Flags = %v, want counterfeit_token", ethTxs[0].Flags)
	}

	// 2. On Arbitrum (L2): scam_fake_tokens is ETH-only, so tierOther row must remain tierOther.
	arbTxs := []payTx{
		{
			TxHash:        "0xarb1",
			Direction:     "in",
			Timestamp:     "2026-10-06T12:00:00Z",
			Amount:        "1000",
			Symbol:        "TETHER_BONUS",
			TokenContract: fakeContract,
			TokenTier:     tierOther,
			Counterparty:  flagTestEVMOther,
			Block:         100,
		},
	}
	if err := applyLocalHits(ctx, store, "arb", arbTxs); err != nil {
		t.Fatalf("applyLocalHits(arb): %v", err)
	}
	applyFlags(arbTxs, "USDT", familyEVM)
	if arbTxs[0].TokenTier != tierOther {
		t.Fatalf("arb TokenTier = %q, want %q (fake token corpus is ETH-only)", arbTxs[0].TokenTier, tierOther)
	}
	if slices.Contains(arbTxs[0].Flags, "counterfeit_token") {
		t.Fatalf("arb Flags = %v, must not contain counterfeit_token", arbTxs[0].Flags)
	}
}

func TestLookalikeBTCStripsSegWitPrefix(t *testing.T) {
	// Different payload right after bc1q (w508 vs xy2k) MUST NOT match even though both share "bc1q"!
	if lookalike("bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4", "bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfj8f3t4", familyBTC) {
		t.Fatalf("two distinct bc1q addresses with only shared bc1q prefix + suffix must NOT match")
	}
	// Matching 4 chars after bc1q ("w508") + matching 4 suffix chars ("f3t4"), case-insensitive:
	if !lookalike("bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4", "BC1QW5081111111111111111111111111111F3T4", familyBTC) {
		t.Fatalf("expected bc1q lookalike after stripping bc1q prefix")
	}
	// Taproot bc1p vs SegWit bc1q must never match even with same body chars:
	if lookalike("bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4", "bc1pw5081111111111111111111111111111f3t4", familyBTC) {
		t.Fatalf("bc1q vs bc1p must NOT match")
	}
	// Legacy P2PKH (1...): strips leading '1', compares next 4 + last 4 case-sensitively:
	if !lookalike("1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa", "1A1zP9999999999999999999999999vfNa", familyBTC) {
		t.Fatalf("expected legacy 1... lookalike match")
	}
	if lookalike("1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa", "1a1zp9999999999999999999999999vfNa", familyBTC) {
		t.Fatalf("legacy 1... lookalike must be case-sensitive")
	}
}

func TestLookalikeSolanaCaseSensitive(t *testing.T) {
	realSol := "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
	mimicSol := "depM11111111111111111111111111111111111EmjN"
	wrongCase := "DEPM11111111111111111111111111111111111EmjN"
	if !lookalike(realSol, mimicSol, familySol) {
		t.Fatalf("expected Solana 4+4 case-sensitive match")
	}
	if lookalike(realSol, wrongCase, familySol) {
		t.Fatalf("expected Solana lookalike to be case-sensitive")
	}
}

func TestApplyFlagsPreservesRBFAndOrdersUnconfirmedLast(t *testing.T) {
	realBTC := "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	mimicBTC := "bc1qw5081111111111111111111111111111f3t4"

	// Unconfirmed 0-conf mempool dust from mimic is at index 0 (Timestamp == "", Block == 0),
	// while confirmed transfer from realBTC is at index 1.
	// applyFlags MUST scan confirmed txs first and unconfirmed mempool txs last, AND keep rbf_signaled!
	txs := []payTx{
		{
			TxHash:       "mempool_0conf_dust",
			Direction:    "in",
			Timestamp:    "",
			Amount:       "0.000005", // < 0.00001 BTC dust threshold
			Symbol:       "BTC",
			TokenTier:    tierNative,
			Counterparty: mimicBTC,
			Block:        0,
			Flags:        []string{"rbf_signaled"},
		},
		{
			TxHash:       "confirmed_real_in",
			Direction:    "in",
			Timestamp:    "2026-10-08T12:00:00Z",
			Amount:       "0.5",
			Symbol:       "BTC",
			TokenTier:    tierNative,
			Counterparty: realBTC,
			Block:        970598,
			Flags:        []string{},
		},
	}

	applyFlags(txs, "BTC", familyBTC)

	if !slices.Contains(txs[0].Flags, "rbf_signaled") {
		t.Fatalf("txs[0] lost rbf_signaled flag: %v", txs[0].Flags)
	}
	if !slices.Contains(txs[0].Flags, "dust") || !slices.Contains(txs[0].Flags, "lookalike") {
		t.Fatalf("txs[0] (mempool 0-conf dust from mimic) flags = %v, want dust + lookalike + rbf_signaled", txs[0].Flags)
	}
	if len(txs[1].Flags) != 0 {
		t.Fatalf("txs[1] (confirmed real transfer) flags = %v, want empty", txs[1].Flags)
	}
}

// counterfeit_deployer marks a transfer whose counterfeit token was created
// by a known serial deployer (ETH: scam_fake_tokens.creator joined with the
// deployer corpus) or whose counterparty is one (every EVM chain: addresses
// are shared). It is a Scam Radar hint, not a list hit, and must survive
// applyFlags, which rebuilds the flags.
func TestCounterfeitDeployerFlag(t *testing.T) {
	ctx := context.Background()
	store := newTestRiskStore(t)
	const (
		deployer     = "0x80d04079ffc53eb14edbeeb37279d126f45552df"
		otherCreator = "0x1234000000000000000000000000000000000002"
		fakeBySerial = "0xfeed000000000000000000000000000000000001"
		fakeByOther  = "0xfeed000000000000000000000000000000000002"
	)
	if err := store.applyScamBatchWithDeployers(ctx, scamEthSourceID, "eth", []scamDayBatch{{
		Day: "2026-10-05",
		FakeTokens: []fakeTokenRow{
			{Contract: fakeBySerial, Symbol: "USDT", Creator: deployer, Transfers: 5, Recipients: 5, FirstSeen: "2026-10-05", LastSeen: "2026-10-05"},
			{Contract: fakeByOther, Symbol: "USDT_REWARD", Creator: otherCreator, Transfers: 2, Recipients: 2, FirstSeen: "2026-10-05", LastSeen: "2026-10-05"},
		},
	}}, []fakeTokenDeployerRow{{Address: deployer, Contracts: 4394, FirstSeen: "2026-05-21", LastSeen: "2026-08-27"}},
		"2026-10-01", "2026-10-05", time.Date(2026, 10, 6, 1, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	ethTxs := []payTx{
		// 0: counterfeit token created by the serial deployer, clean counterparty.
		{TxHash: "0x01", Direction: "in", Timestamp: "2026-10-06T12:00:00Z", Amount: "1000", Symbol: "USDT",
			TokenContract: fakeBySerial, TokenTier: tierCounterfeit, Counterparty: flagTestEVMOther, Block: 100},
		// 1: counterfeit token (re-tiered from other) by a one-off creator.
		{TxHash: "0x02", Direction: "in", Timestamp: "2026-10-06T12:01:00Z", Amount: "5", Symbol: "USDT_REWARD",
			TokenContract: fakeByOther, TokenTier: tierOther, Counterparty: flagTestEVMReal, Block: 101},
		// 2: zero-value official USDT sent by the deployer itself.
		{TxHash: "0x03", Direction: "in", Timestamp: "2026-10-06T12:02:00Z", Amount: "0", Symbol: "USDT",
			TokenTier: tierNative, Counterparty: "0x" + strings.ToUpper(deployer[2:]), Block: 102},
	}
	if err := applyLocalHits(ctx, store, "eth", ethTxs); err != nil {
		t.Fatalf("applyLocalHits(eth): %v", err)
	}
	applyFlags(ethTxs, "USDT", familyEVM)
	if !slices.Contains(ethTxs[0].Flags, "counterfeit_deployer") || !slices.Contains(ethTxs[0].Flags, "counterfeit_token") {
		t.Errorf("token by serial deployer flags = %v, want counterfeit_token + counterfeit_deployer", ethTxs[0].Flags)
	}
	if len(ethTxs[0].CounterpartyHits) != 0 {
		t.Errorf("token-creator hit must not tag the clean counterparty: hits = %v", ethTxs[0].CounterpartyHits)
	}
	if ethTxs[1].TokenTier != tierCounterfeit || slices.Contains(ethTxs[1].Flags, "counterfeit_deployer") {
		t.Errorf("one-off counterfeit = tier %q flags %v, want counterfeit without counterfeit_deployer", ethTxs[1].TokenTier, ethTxs[1].Flags)
	}
	if !slices.Contains(ethTxs[2].Flags, "counterfeit_deployer") || slices.Contains(ethTxs[2].Flags, "counterparty_listed") ||
		!reflect.DeepEqual(ethTxs[2].CounterpartyHits, []string{"fake_token_deployers"}) {
		t.Errorf("transfer from the deployer = flags %v hits %v, want counterfeit_deployer + [fake_token_deployers], not counterparty_listed",
			ethTxs[2].Flags, ethTxs[2].CounterpartyHits)
	}

	// L2: the counterparty check applies (EVM addresses are shared); the
	// token-creator check does not (an L2 token contract is a different
	// contract and scam_fake_tokens is Ethereum-only).
	arbTxs := []payTx{
		{TxHash: "0xa1", Direction: "in", Timestamp: "2026-10-06T12:00:00Z", Amount: "1000", Symbol: "USDT",
			TokenContract: fakeBySerial, TokenTier: tierCounterfeit, Counterparty: flagTestEVMOther, Block: 100},
		{TxHash: "0xa2", Direction: "out", Timestamp: "2026-10-06T12:01:00Z", Amount: "25", Symbol: "USDT",
			TokenTier: tierNative, Counterparty: deployer, Block: 101},
	}
	if err := applyLocalHits(ctx, store, "arb", arbTxs); err != nil {
		t.Fatalf("applyLocalHits(arb): %v", err)
	}
	applyFlags(arbTxs, "USDT", familyEVM)
	if slices.Contains(arbTxs[0].Flags, "counterfeit_deployer") {
		t.Errorf("arb token-creator check must not apply: flags = %v", arbTxs[0].Flags)
	}
	if !slices.Contains(arbTxs[1].Flags, "counterfeit_deployer") {
		t.Errorf("arb transfer to the deployer flags = %v, want counterfeit_deployer", arbTxs[1].Flags)
	}

	// TRON addresses never match the EVM corpus.
	tronTxs := []payTx{{TxHash: "t1", Direction: "in", Timestamp: "2026-10-06T12:00:00Z", Amount: "5", Symbol: "USDT",
		TokenTier: tierNative, Counterparty: flagTestTronReal, Block: 1}}
	if err := applyLocalHits(ctx, store, "tron", tronTxs); err != nil {
		t.Fatalf("applyLocalHits(tron): %v", err)
	}
	applyFlags(tronTxs, "USDT", familyTron)
	if slices.Contains(tronTxs[0].Flags, "counterfeit_deployer") {
		t.Errorf("tron flags = %v, want no counterfeit_deployer", tronTxs[0].Flags)
	}
}

func TestFlagFailedOutgoingAndTierOtherOutgoingToLookalike(t *testing.T) {
	txs := []payTx{
		// 0: Trusted counterparty first.
		{
			TxHash:       "0x01",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "500",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMReal,
			Block:        100,
		},
		// 1: Failed outgoing transfer (e.g. OUT_OF_ENERGY / revert) to lookalike:
		// MUST flag both "failed" and "sent_to_lookalike" and MUST NOT upgrade mimic to trustHigh.
		{
			TxHash:       "0x02",
			Direction:    "out",
			Timestamp:    "2026-10-06T12:01:00Z",
			Amount:       "100",
			TokenTier:    tierNative,
			Counterparty: flagTestEVMMimic,
			Block:        101,
			Failed:       true,
		},
		// 2: Spoofed outgoing Transfer event on tierOther contract to lookalike:
		// MUST flag "lookalike".
		{
			TxHash:        "0x03",
			Direction:     "out",
			Timestamp:     "2026-10-06T12:02:00Z",
			Amount:        "100",
			Symbol:        "REWARD",
			TokenContract: "0xdead000000000000000000000000000000000099",
			TokenTier:     tierOther,
			Counterparty:  flagTestEVMMimic,
			Block:         102,
		},
	}

	applyFlags(txs, "USDT", familyEVM)

	if !slices.Contains(txs[1].Flags, "failed") || !slices.Contains(txs[1].Flags, "sent_to_lookalike") {
		t.Fatalf("failed outgoing to lookalike flags = %v, want [failed sent_to_lookalike]", txs[1].Flags)
	}
	if !slices.Contains(txs[2].Flags, "lookalike") {
		t.Fatalf("tierOther outgoing to lookalike flags = %v, want [lookalike]", txs[2].Flags)
	}
}

func TestFlagFailedIncomingGetsFailedFlag(t *testing.T) {
	txs := []payTx{
		{
			TxHash:       "sig_failed_in",
			Direction:    "in",
			Timestamp:    "2026-10-06T12:00:00Z",
			Amount:       "50",
			TokenTier:    tierNative,
			Counterparty: "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM",
			Block:        455000100,
			Failed:       true,
		},
	}
	applyFlags(txs, "USDC", familySol)
	if !slices.Contains(txs[0].Flags, "failed") {
		t.Fatalf("failed incoming Solana tx flags = %v, want [failed]", txs[0].Flags)
	}
}

func TestFlagSameBlockBackrunPoisoningAndTronMillisecondOrder(t *testing.T) {
	t.Run("same_block_evm_backrun_with_lexicographically_smaller_hash", func(t *testing.T) {
		txs := []payTx{
			// Poisoner landed in same block 200 with smaller TxHash "0x0001" (e.g. non-dust 1.00 USDT backrun).
			{
				TxHash:       "0x0001",
				Direction:    "in",
				Timestamp:    "2026-10-06T12:00:00Z",
				Amount:       "1.00",
				TokenTier:    tierNative,
				Counterparty: flagTestEVMMimic,
				Block:        200,
			},
			// Victim's genuine outgoing transfer in same block 200 with larger TxHash "0xfff0".
			{
				TxHash:       "0xfff0",
				Direction:    "out",
				Timestamp:    "2026-10-06T12:00:00Z",
				Amount:       "500",
				TokenTier:    tierNative,
				Counterparty: flagTestEVMReal,
				Block:        200,
			},
		}
		applyFlags(txs, "USDT", familyEVM)
		if !slices.Contains(txs[0].Flags, "lookalike") {
			t.Fatalf("same-block backrun poisoner flags = %v, want [lookalike]", txs[0].Flags)
		}
		if len(txs[1].Flags) != 0 {
			t.Fatalf("victim genuine outgoing flags = %v, want empty", txs[1].Flags)
		}
	})

	t.Run("tron_same_second_millisecond_ordering", func(t *testing.T) {
		const (
			tronSelf  = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
			tronReal  = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
			tronMimic = "TLa2f1111111111111111111111111YjU7"
			usdtTron  = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
		)
		var realTRC, mimicTRC tronTRC20Row
		_ = json.Unmarshal([]byte(`{"transaction_id":"ffff000000000000000000000000000000000000000000000000000000000001","type":"Transfer","from":"`+tronReal+`","to":"`+tronSelf+`","value":"100000000","block_timestamp":1759600000100,"token_info":{"symbol":"USDT","address":"`+usdtTron+`","decimals":6}}`), &realTRC)
		_ = json.Unmarshal([]byte(`{"transaction_id":"0001000000000000000000000000000000000000000000000000000000000002","type":"Transfer","from":"`+tronMimic+`","to":"`+tronSelf+`","value":"2000000","block_timestamp":1759600000900,"token_info":{"symbol":"USDT","address":"`+usdtTron+`","decimals":6}}`), &mimicTRC)
		realRow, ok1 := convertTronTRC20Row(realTRC, "USDT", tronSelf, false)
		mimicRow, ok2 := convertTronTRC20Row(mimicTRC, "USDT", tronSelf, false)
		if !ok1 || !ok2 {
			t.Fatalf("convertTronTRC20Row ok1=%v ok2=%v", ok1, ok2)
		}
		txs := []payTx{mimicRow, realRow}
		applyFlags(txs, "USDT", familyTron)
		if !slices.Contains(txs[0].Flags, "lookalike") {
			t.Fatalf("later-ms TRON mimic in same second flags = %v, want [lookalike]", txs[0].Flags)
		}
	})
}

func TestNormalizeMimicSymbolMathAlphanumericAndSolanaCounterfeitQuoting(t *testing.T) {
	for raw, want := range map[string]string{
		"𝐔𝐒𝐃𝐓":       "USDT",
		"𝚄𝚂𝙳𝙲":       "USDC",
		"𝕌𝕊𝔻ℂ":       "USDC",
		"𝔘𝔖𝔇ℭ":       "USDC",
		"ⓊⓈⒹⓉ":       "USDT",
		"ⓊⓈⒹⒸ":       "USDC",
		"𝗨𝗦𝗗𝗧":       "USDT",
		"U\u0301SDT": "USDT",
		"𝐔𝐒𝐃𝐓𝟎":      "USDT",
	} {
		if got := normalizeMimicSymbol(raw); got != want {
			t.Errorf("normalizeMimicSymbol(%q) = %q, want %q", raw, got, want)
		}
	}

	fakeMint := testSolMintPubkey(777)
	otherMint := testSolMintPubkey(778)
	pdaFake, _ := deriveSolanaMetadataPDA(fakeMint)
	fakeMetaB64 := base64.StdEncoding.EncodeToString(buildMetaplexMetadataBytes("Fake USD", "𝐔𝐒𝐃𝐂"))
	otherMetaB64 := base64.StdEncoding.EncodeToString(buildMetaplexMetadataBytes("Weird", "BONK\u202eX"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		var keys []string
		_ = json.Unmarshal(req.Params[0], &keys)
		var vals []string
		for _, k := range keys {
			if k == pdaFake {
				vals = append(vals, `{"data":["`+fakeMetaB64+`","base64"]}`)
			} else {
				vals = append(vals, `{"data":["`+otherMetaB64+`","base64"]}`)
			}
		}
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":1},"value":[` + strings.Join(vals, ",") + `]}}`))
	}))
	defer srv.Close()

	txs := finalizeSolanaPayTxs(context.Background(), NewCache(time.Minute), []string{srv.URL}, []rawSolTransfer{
		{txHash: "s1", direction: "in", timestamp: "2026-10-20T12:00:00Z", rawAmount: big.NewInt(1_000_000), decimals: 6, mint: fakeMint, slot: 2},
		{txHash: "s2", direction: "in", timestamp: "2026-10-20T12:00:00Z", rawAmount: big.NewInt(1_000_000), decimals: 6, mint: otherMint, slot: 1},
	}, "USDC")
	if len(txs) != 2 {
		t.Fatalf("len(txs) = %d, want 2", len(txs))
	}
	if txs[0].TokenTier != tierCounterfeit || !strings.HasPrefix(txs[0].Symbol, `"`) {
		t.Errorf("Solana counterfeit row = tier %q symbol %q, want tierCounterfeit and quoted symbol", txs[0].TokenTier, txs[0].Symbol)
	}
	if strings.ContainsRune(txs[1].Symbol, '\u202e') {
		t.Errorf("Solana tierOther symbol retained BiDi control rune: %q", txs[1].Symbol)
	}
}

func TestApplyFakeTokenSetQueriesOnlyCandidateContracts(t *testing.T) {
	ctx := context.Background()
	baseStore := newTestRiskStore(t)

	var lastFakeQuery atomic.Value
	dsn := "file:" + filepath.Join(t.TempDir(), "fakeq.db") + "?_pragma=journal_mode(WAL)"
	countingDB := sql.OpenDB(&queryCountingConnector{
		dsn:           dsn,
		drv:           baseStore.db.Driver(),
		lastFakeQuery: &lastFakeQuery,
	})
	defer countingDB.Close()
	if _, err := countingDB.Exec(riskSchema); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	store := &riskStore{db: countingDB}
	const fakeContract = "0xdeadbeef0000000000000000000000000000cafe"
	if err := store.upsertFakeTokens(ctx, "eth", []fakeTokenRow{{
		Contract: fakeContract, Symbol: "BONUS", Transfers: 10, Recipients: 5, FirstSeen: "2026-10-05", LastSeen: "2026-10-05",
	}}); err != nil {
		t.Fatalf("upsertFakeTokens: %v", err)
	}

	txs := []payTx{{
		TxHash:        "0x1",
		Direction:     "in",
		Amount:        "10",
		Symbol:        "BONUS",
		TokenContract: fakeContract,
		TokenTier:     tierOther,
		Counterparty:  flagTestEVMOther,
	}}
	if err := applyFakeTokenSet(ctx, store, "eth", txs); err != nil {
		t.Fatalf("applyFakeTokenSet: %v", err)
	}
	q, _ := lastFakeQuery.Load().(string)
	if !strings.Contains(q, "contract IN") {
		t.Fatalf("applyFakeTokenSet SQL = %q, want scoped `contract IN (...)` query instead of full-table scan", q)
	}
	if txs[0].TokenTier != tierCounterfeit {
		t.Fatalf("TokenTier = %q, want tierCounterfeit", txs[0].TokenTier)
	}
}

func TestApplyFlagsBTCCoInputsLinearTimeAndNoCoInputTrust(t *testing.T) {
	// 1. Correctness: secondary co-inputs must NOT enter trust (so a later tx matching a
	// secondary batch UTXO is not misflagged), while primary counterparties DO enter trust.
	const (
		primary1 = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
		coInput1 = "1BoatSLRHtKNngkdXEeobR76b53LETtpyT"
		mimicCo  = "1Boat999999999999999999999999TtpyT"
		mimicPri = "1A1zP9999999999999999999999999vfNa"
	)
	txs := []payTx{
		{
			TxHash:       "tx_newer_mimic_co",
			Direction:    "in",
			Timestamp:    "2026-10-08T12:03:00Z",
			Amount:       "0.5",
			Symbol:       "BTC",
			TokenTier:    tierNative,
			Counterparty: mimicCo,
			Block:        970603,
		},
		{
			TxHash:       "tx_newer_mimic_pri",
			Direction:    "in",
			Timestamp:    "2026-10-08T12:02:00Z",
			Amount:       "0.5",
			Symbol:       "BTC",
			TokenTier:    tierNative,
			Counterparty: mimicPri,
			Block:        970602,
		},
		{
			TxHash:         "tx_older_batch",
			Direction:      "in",
			Timestamp:      "2026-10-08T12:00:00Z",
			Amount:         "1.0",
			Symbol:         "BTC",
			TokenTier:      tierNative,
			Counterparty:   primary1,
			InputAddresses: []string{primary1, coInput1},
			Block:          970600,
		},
	}
	applyFlags(txs, "BTC", familyBTC)
	if slices.Contains(txs[0].Flags, "lookalike") {
		t.Fatalf("tx matching secondary co-input got Flags = %v, want no lookalike (co-inputs must not enter trust)", txs[0].Flags)
	}
	if !slices.Contains(txs[1].Flags, "lookalike") {
		t.Fatalf("tx matching primary counterparty got Flags = %v, want lookalike", txs[1].Flags)
	}

	// 2. Performance regression guard: 200 incoming BTC txs × 50 distinct inputs each
	// previously took ~15.9s due to quadratic co-input trust growth + linear scan.
	heavy := make([]payTx, 200)
	base := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	for i := range heavy {
		inputs := make([]string, 50)
		for j := range inputs {
			inputs[j] = fmt.Sprintf("bc1q%04x%026d%04x", i, i*100+j, j)
		}
		heavy[i] = payTx{
			TxHash:         fmt.Sprintf("tx_%04d", i),
			Direction:      "in",
			Timestamp:      base.Add(time.Duration(200-i) * time.Minute).Format(time.RFC3339),
			Amount:         "0.25",
			Symbol:         "BTC",
			TokenTier:      tierNative,
			Counterparty:   inputs[0],
			InputAddresses: inputs,
			Block:          uint64(970800 - i),
		}
	}
	start := time.Now()
	applyFlags(heavy, "BTC", familyBTC)
	elapsed := time.Since(start)
	t.Logf("applyFlags on 200 BTC txs × 50 distinct inputs: %v", elapsed)
	if elapsed > time.Second {
		t.Fatalf("applyFlags on 200 txs × 50 inputs took %v, want <= 1s (O(N) indexed)", elapsed)
	}

	// 3. Large input batch local list screening (> 1,000 distinct inputs chunked cleanly).
	store := newTestRiskStore(t)
	targetOFAC := heavy[199].InputAddresses[49]
	if err := store.replaceList(context.Background(), "ofac", []listEntry{{Address: targetOFAC, Label: "SDN"}}, "h", time.Now()); err != nil {
		t.Fatalf("replaceList: %v", err)
	}
	if err := applyLocalHits(context.Background(), store, "btc", heavy); err != nil {
		t.Fatalf("applyLocalHits on 10,000 inputs: %v", err)
	}
	if !slices.Contains(heavy[199].Flags, "counterparty_listed") || heavy[199].flaggedCounterparty != targetOFAC {
		t.Fatalf("heavy[199] Flags=%v flaggedCounterparty=%q, want counterparty_listed on %s", heavy[199].Flags, heavy[199].flaggedCounterparty, targetOFAC)
	}
}
