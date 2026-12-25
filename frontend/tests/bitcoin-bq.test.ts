// Bitcoin BigQuery jobs panel, Run now flow and loopback-only rule (the same
// model as the Stablecoin BigQuery jobs panel).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const readBitcoinSrc = (file: string): string =>
  readFileSync(new URL(`../src/opendata/bitcoin/${file}`, import.meta.url), 'utf8');

test('Bitcoin status chip is an accessible button that opens the BigQuery jobs panel, and the disabled switch says how to get data', () => {
  const dashSrc = readBitcoinSrc('BitcoinDashboard.tsx');
  const chipSrc = readBitcoinSrc('BigQueryStatusChip.tsx');
  const switchSrc = readBitcoinSrc('BigQuerySwitch.tsx');

  assert.ok(
    chipSrc.includes('<button') &&
      chipSrc.includes('aria-expanded={open}') &&
      chipSrc.includes('aria-controls="btc-bq-jobs-panel"') &&
      dashSrc.includes('BigQueryJobsPanel') &&
      dashSrc.includes('onToggle'),
    'BigQueryStatusChip must be a real <button> with aria-expanded that toggles BigQueryJobsPanel',
  );
  assert.ok(
    switchSrc.includes('No on-chain data yet: run a job once, or turn on the schedule.') &&
      switchSrc.includes('Open jobs panel') &&
      dashSrc.includes('onOpenJobs'),
    'The disabled Show BigQuery panels switch must explain how to get data and offer a button that opens the jobs panel',
  );
  // /meta polls every 5 s while a job runs, then the tabs reload once.
  assert.ok(
    dashSrc.includes('5_000') && dashSrc.includes('.running'),
    'BitcoinDashboard must poll /meta every 5 s while a BigQuery job is running',
  );
});

test('Bitcoin jobs panel renders schedule status with conf.yaml snippets, the budget bar, the 06:30 UTC settle note and a native <dialog>; the UTXO baseline is status-only', () => {
  const panelSrc = readBitcoinSrc('BigQueryJobsPanel.tsx');

  assert.ok(
    panelSrc.includes('on (hourly)') &&
      panelSrc.includes('every ${cadenceDays} days') &&
      panelSrc.includes('off: set') &&
      panelSrc.includes('bitcoin.bigquery.jobs: true') &&
      panelSrc.includes('bitcoin.bigquery.coin_age.enabled: true') &&
      panelSrc.includes('06:30 UTC') &&
      panelSrc.includes('Budget this month:') &&
      panelSrc.includes('<dialog') &&
      panelSrc.includes('aria-live') &&
      panelSrc.includes('Reserved while running') &&
      panelSrc.includes('If the fresh dry-run estimate grows by more than 10% before confirmation, the run is refused.') &&
      panelSrc.includes('--bitcoin-bq-resume'),
    'BigQueryJobsPanel must render schedule status, copyable snippets, budget bar, settle note, reservation, native <dialog> and aria-live status',
  );

  // Only Job A and Job B get Run now; Job C (~687 GiB, 30-day lock) shows its
  // status and CLI command.
  const runnable = panelSrc.match(/const RUNNABLE_JOBS = \[([^\]]*)\]/);
  assert.ok(runnable, 'BigQueryJobsPanel must declare RUNNABLE_JOBS');
  assert.equal(runnable[1].replace(/\s/g, ''), "'btc_onchain','btc_coinage'");
  assert.ok(
    panelSrc.includes('btc_utxo_baseline') && panelSrc.includes('Not run from this panel') && panelSrc.includes('--yes'),
    'The UTXO baseline row must show its CLI commands and say it does not run from the panel',
  );
  assert.ok(
    panelSrc.includes('nothingToDoDayByJob[jobId] === settledThrough') &&
      panelSrc.includes('bigquery.coin_age_enabled === false') &&
      panelSrc.includes('Disabled in conf.yaml') &&
      panelSrc.includes('pendingEst.budget_used_bytes + pendingEst.reserve_bytes'),
    'BigQueryJobsPanel must tie nothing_to_do to settledThrough so it clears at 06:30 UTC, disable Run now when coin_age.enabled is false, and compute Budget after this run with reserve_bytes',
  );
});

test('confirm flow calls estimate then run with X-BigLens-Action: bitcoin-bq, times are UTC, and missing values render —', async () => {
  const { fmtBytesGiB, fmtLastRunUTC, fmtNextCheckUTC, mapBitcoinBQError, settledThroughUTC } = await import(
    '../src/opendata/bitcoin/format.ts'
  );
  const { estimateBitcoinBQJob, runBitcoinBQJob } = await import('../src/opendata/bitcoin/api.ts');

  // Missing values render "—".
  assert.equal(fmtBytesGiB(null), '—');
  assert.equal(fmtBytesGiB(undefined), '—');
  assert.equal(fmtBytesGiB(Number.NaN), '—');
  assert.equal(fmtBytesGiB(1073741824), '1.00 GiB');
  assert.equal(fmtNextCheckUTC(null, '2026-10-19T13:21:00Z'), '—');
  assert.equal(fmtLastRunUTC(null), '—');
  assert.equal(fmtLastRunUTC({}), '—');
  assert.equal(settledThroughUTC(undefined), null);

  // Times are UTC; the weekly coin-age check is days away.
  assert.equal(fmtNextCheckUTC('2026-10-19T14:00:00Z', '2026-10-19T13:21:00Z'), '2026-10-19 14:00 UTC (in 39m)');
  assert.equal(fmtNextCheckUTC('2026-10-26T07:00:00Z', '2026-10-19T14:00:00Z'), '2026-10-26 07:00 UTC (in 6d 17h)');
  assert.equal(
    fmtLastRunUTC({
      last_run_at: '2026-10-19T13:21:00Z',
      last_run_trigger: 'manual',
      last_run_result: 'ok',
      last_run_bytes_billed: 555745280,
    }),
    '2026-10-19 13:21 UTC · manual · ok · 0.52 GiB',
  );

  // A UTC day settles at 06:30 UTC the next day: when the next settle is
  // 2026-10-20 06:30, manual runs can fetch through 2026-10-18.
  assert.equal(settledThroughUTC('2026-10-20T06:30:00Z'), '2026-10-18');

  // Plain error mapping for 403, 409 and 429.
  assert.match(mapBitcoinBQError(403, ''), /this computer|loopback|127\.0\.0\.1/i);
  assert.match(mapBitcoinBQError(429, 'rate limited: wait 180s'), /5 minutes|wait 180s/i);
  assert.match(mapBitcoinBQError(409, 'estimate changed by more than 10%'), /estimate changed/i);
  assert.match(mapBitcoinBQError(409, 'nothing to do: already synced through the latest settled UTC day'), /settled/i);
  assert.match(mapBitcoinBQError(409, 'over_budget: estimated run exceeds remaining monthly budget'), /budget/i);
  assert.match(mapBitcoinBQError(409, 'hard_cap_exceeded: estimated scan exceeds the 256 GiB per-run safety cap'), /256 GiB/i);
  assert.match(mapBitcoinBQError(409, 'btc_coinage is disabled: set bitcoin.bigquery.coin_age.enabled: true in conf.yaml'), /disabled/i);

  // Estimate first, then run with confirmed_estimate_bytes and the bitcoin-bq action header.
  const calls: { url: string; body: unknown; headers: Record<string, string> }[] = [];
  const fakePost = async <T>(url: string, body: unknown, config?: { headers?: Record<string, string> }): Promise<{ data: T }> => {
    calls.push({ url, body, headers: config?.headers ?? {} });
    if (url.includes('/bigquery/estimate')) {
      return {
        data: {
          job: 'btc_coinage',
          window_from: '2026-10-16',
          window_to: '2026-10-18',
          estimated_bytes: 107374182400,
          estimated_usd: 0.61,
          reserve_bytes: 134217728000,
          pricing_note: 'Estimated at $6.25/TiB; BigQuery bills actual bytes scanned.',
          budget_used_bytes: 0,
          budget_limit_bytes: 2199023255552,
          fits_budget: true,
          nothing_to_do: false,
        } as T,
      };
    }
    return { data: { status: 'started', job: 'btc_coinage' } as T };
  };

  const est = await estimateBitcoinBQJob('btc_coinage', fakePost);
  assert.equal(est.estimated_bytes, 107374182400);
  const runRes = await runBitcoinBQJob('btc_coinage', est.estimated_bytes, fakePost);
  assert.equal(runRes.status, 'started');

  assert.equal(calls.length, 2);
  assert.equal(calls[0].url, '/api/opendata/bitcoin/bigquery/estimate?job=btc_coinage');
  assert.equal(calls[0].headers['X-BigLens-Action'], 'bitcoin-bq');
  assert.equal(calls[0].headers['Content-Type'], 'application/json');
  assert.equal(calls[1].url, '/api/opendata/bitcoin/bigquery/run?job=btc_coinage');
  assert.deepEqual(calls[1].body, { confirmed_estimate_bytes: 107374182400 });
  assert.equal(calls[1].headers['X-BigLens-Action'], 'bitcoin-bq');
  assert.equal(calls[1].headers['Content-Type'], 'application/json');
});

test('README Bitcoin section documents the BigQuery jobs panel, Run now, cost note, and loopback-only rule', () => {
  const readmeSrc = readFileSync(new URL('../../README.md', import.meta.url), 'utf8');
  const btcIdx = readmeSrc.indexOf('### Bitcoin');
  const nextSectionIdx = readmeSrc.indexOf('### Stablecoins', btcIdx);
  const btcSection = readmeSrc.slice(btcIdx, nextSectionIdx);

  assert.ok(
    btcSection.includes('BigQuery jobs') &&
      btcSection.includes('Run now') &&
      btcSection.includes('$6.25/TiB') &&
      btcSection.includes('127.0.0.1') &&
      btcSection.includes('X-BigLens-Action: bitcoin-bq'),
    'README Bitcoin section must document the BigQuery jobs panel, Run now flow, $6.25/TiB cost note, and loopback-only rule',
  );
});

test('UTXO baseline UI calls send X-BigLens-Action: bitcoin-bq and HoldersTab exposes Re-estimate recovery', async () => {
  const { confirmBitcoinBaseline, dryRunBitcoinBaseline } = await import('../src/opendata/bitcoin/api.ts');
  const holdersSrc = readBitcoinSrc('HoldersTab.tsx');

  const calls: { url: string; body: unknown; headers: Record<string, string> }[] = [];
  const fakePost = async <T>(url: string, body: unknown, config?: { headers?: Record<string, string> }): Promise<{ data: T }> => {
    calls.push({ url, body, headers: config?.headers ?? {} });
    if ((body as { action?: string })?.action === 'dry_run') {
      return {
        data: {
          as_of: '2026-10-18',
          estimated_bytes: 737981235200,
          estimated_gib: 687.3,
          estimated_usd: 4.2,
          token: 'tok-123',
        } as T,
      };
    }
    return { data: { available: false, building: true } as T };
  };

  const plan = await dryRunBitcoinBaseline(fakePost);
  assert.equal(plan.token, 'tok-123');
  await confirmBitcoinBaseline(plan.token!, fakePost);

  assert.equal(calls.length, 2);
  assert.equal(calls[0].headers['X-BigLens-Action'], 'bitcoin-bq');
  assert.equal(calls[1].headers['X-BigLens-Action'], 'bitcoin-bq');
  assert.deepEqual(calls[1].body, { action: 'confirm', token: 'tok-123' });

  assert.ok(
    holdersSrc.includes('Re-estimate') &&
      holdersSrc.includes('cdd_sat_days_str') &&
      !holdersSrc.includes("(latestCoinage.sopr_adjusted ?? 0).toFixed(4)"),
    'HoldersTab must offer Re-estimate on baseline plans, export cdd_sat_days_str, and never format null sopr_adjusted as 0.0000',
  );
});

test('BigQueryJobsPanel locks concurrent Run now dry-runs, BitcoinDashboard pauses hidden tabs, NodeMap validates GeoJSON, and costPerBtc supports $0/kWh', async () => {
  const { isValidWorldGeoJSON } = await import('../src/opendata/bitcoin/format.ts');
  const { btcPerThDay, costPerBtc } = await import('../src/opendata/bitcoin/miningMath.ts');

  assert.equal(isValidWorldGeoJSON(null), false);
  assert.equal(isValidWorldGeoJSON({ type: 'FeatureCollection', features: [] }), false);
  assert.equal(isValidWorldGeoJSON({ type: 'FeatureCollection', features: [{}] }), true);

  // $0/kWh (stranded/curtailed power) produces $0 cost, whereas negative or missing inputs return NaN.
  assert.equal(costPerBtc(0.00045, 17.5, 0, { pue: 1.05, poolFeePct: 1 }), 0);
  assert.ok(Number.isNaN(costPerBtc(0.00045, 17.5, -0.01, { pue: 1.05, poolFeePct: 1 })));
  assert.ok(Number.isNaN(costPerBtc(0, 17.5, 0.06, { pue: 1.05, poolFeePct: 1 })));
  assert.equal(btcPerThDay(0.00045, 0) * 1e8, 45);

  const panelSrc = readBitcoinSrc('BigQueryJobsPanel.tsx');
  const dashSrc = readBitcoinSrc('BitcoinDashboard.tsx');
  const overviewSrc = readBitcoinSrc('OverviewTab.tsx');
  const miningSrc = readBitcoinSrc('MiningTab.tsx');
  const lockedSrc = readBitcoinSrc('BigQueryLocked.tsx');

  assert.ok(
    panelSrc.includes('estimatingJob !== null') &&
      panelSrc.includes('pendingEst !== null') &&
      panelSrc.includes('estimateSeqRef'),
    'BigQueryJobsPanel must lock all Run now buttons while an estimate or confirmation dialog is active',
  );
  assert.ok(
    dashSrc.includes("'btc-meta'") &&
      dashSrc.includes("active={activeTab === 'overview'}") &&
      dashSrc.includes("active={activeTab === 'mining'}"),
    'BitcoinDashboard must keep /meta key stable across refreshes and pause hidden tab pollers via active prop',
  );
  assert.ok(
    overviewSrc.includes('logSafe(') &&
      miningSrc.includes('(data.nodes.core_versions ?? [])') &&
      lockedSrc.includes('Scheduled BigQuery sync is enabled'),
    'OverviewTab must guard log-axis series, MiningTab must null-coalesce node buckets, and BigQueryLocked must render scheduled cold-start copy',
  );
});

test('Wave 3 UI fixes: fmtBTCExact precision, 140 vB ticker, NodeMap overrides, scoped window selector, Fees 1w note', async () => {
  const { fmtBTCExact, fmtBTCExactFromSats } = await import('../src/opendata/bitcoin/format.ts');
  assert.equal(fmtBTCExactFromSats(2011660312500000, 4), '20,116,603.1250 BTC');
  assert.equal(fmtBTCExact(20116603.12, 2), '20,116,603.12 BTC');
  assert.equal(fmtBTCExact(null, 4), '—');

  const tickerSrc = readBitcoinSrc('BitcoinTicker.tsx');
  assert.ok(tickerSrc.includes('140 vB P2WPKH') && !tickerSrc.includes('141 vB'), 'BitcoinTicker must show 140 vB P2WPKH');

  const nodeMapSrc = readBitcoinSrc('NodeMap.tsx');
  assert.ok(
    nodeMapSrc.includes("CN: 'China'") &&
      nodeMapSrc.includes("RS: 'Republic of Serbia'") &&
      nodeMapSrc.includes("AE: 'United Arab Emirates'") &&
      nodeMapSrc.includes('No clearnet nodes reported'),
    'NodeMap must map CN/RS/AE and avoid false 0% on unmapped polygons',
  );

  const dashSrc = readBitcoinSrc('BitcoinDashboard.tsx');
  assert.ok(
    dashSrc.includes("activeTab === 'holders' || (activeTab === 'fees' && bqControl.show)"),
    'Global window selector must only render on tabs that consume days (D5)',
  );

  const feesSrc = readBitcoinSrc('FeesTab.tsx');
  assert.ok(feesSrc.includes('1w minimum window'), 'FeesTab must note 1w minimum window when 24h selected');
});

test('Wave 3 tab polish: split basis curves, Coinbase CDE label, Holders fallbacks & clean copy, Mining formula/neutral dash', () => {
  const marketsSrc = readBitcoinSrc('MarketsTab.tsx');
  assert.ok(marketsSrc.includes("'Coinbase (Spot / CDE)'") && !marketsSrc.includes('INTX'), 'MarketsTab must drop retired INTX label');
  assert.ok(marketsSrc.includes("name: 'Deribit'") && marketsSrc.includes("name: 'Kraken'"), 'Basis curve must split Deribit and Kraken series');
  assert.ok(marketsSrc.includes('Hyperliquid vs non-CME CEX OI'), 'DEX share subtitle must match non-CME denominator');
  assert.ok(marketsSrc.includes('population SD'), 'RV30 tooltip must document /N population SD (D2)');

  const holdersSrc = readBitcoinSrc('HoldersTab.tsx');
  assert.ok(!holdersSrc.includes('`btc_coinage`'), 'HoldersTab must not render literal Markdown backticks');
  assert.ok(holdersSrc.includes('of 21M max supply') && !holdersSrc.includes('} dominance'), 'HoldersTab must label treasury % as % of 21M max supply, not dominance');
  assert.ok(holdersSrc.includes('latestSharePct'), 'HoldersTab must fall back to latest non-null exchange_share_pct');
  assert.ok(holdersSrc.includes("r.blocked === 'price_history_incomplete'"), 'HoldersTab must keep price_history_incomplete rows for satoshi-only HODL/LTH/STH charts');
  assert.ok(holdersSrc.includes('Top 20 largest dormant UTXO spends'), 'Whale table note must not claim oldest/largest');

  const miningSrc = readBitcoinSrc('MiningTab.tsx');
  assert.ok(miningSrc.includes('Hashrate (3d)'), 'MiningTab KPI must label 3d current_hashrate_ehs honestly');
  assert.ok(miningSrc.includes('/ 10¹⁸'), 'MiningTab implied hashrate HelpTip must include / 10^18');
  assert.ok(miningSrc.includes('effectivePrice > 0 && nowBtcPerPH > 0 && Number.isFinite(elec)'), 'MiningTab Break-even color must stay neutral when elec is invalid');
  assert.ok(!miningSrc.includes('§10.2') && !miningSrc.includes('§7.2'), 'MiningTab must not leak internal § section refs');

  const valSrc = readBitcoinSrc('ValuationTab.tsx');
  assert.ok(valSrc.includes('BTC close dots colored by 200WMA 4-week % change'), 'ValuationTab note must describe BTC close dots');

  const chipSrc = readBitcoinSrc('BigQueryStatusChip.tsx');
  assert.ok(!chipSrc.includes('statuses?.rollup'), 'BigQueryStatusChip must remove dead statuses?.rollup lookup');
});


